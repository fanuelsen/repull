package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"strings"

	"github.com/fanuelsen/repull/internal/engine"
)

// replacement holds everything needed to create a container's replacement.
type replacement struct {
	// body is the POST /containers/create body.
	body map[string]any
	// additionalNetworks are connected after creation (Docker only allows one
	// at create time). Sorted.
	additionalNetworks []string
	// endpoints holds the sanitized endpoint settings for every network, keyed by network name.
	endpoints map[string]engine.Endpoint
}

// shallowCopy returns a new map with v's top-level entries, or an empty map
// when v is not a JSON object. Editing the copy's keys never touches v.
func shallowCopy(v any) map[string]any {
	m, _ := v.(map[string]any)
	out := make(map[string]any, len(m))
	for k, val := range m {
		out[k] = val
	}
	return out
}

// sanitizeEndpoint drops the old container's short ID from an endpoint's
// aliases. Docker and Compose add that alias automatically; carrying it over
// would leave a DNS name pointing at the old container's ID. Runtime state
// (endpoint ID, assigned IP, DNS names) never reaches here: engine.Endpoint
// has no fields for it, so it is dropped on decode. The MAC address is
// handled by buildReplacement.
func sanitizeEndpoint(ep engine.Endpoint, oldContainerID string) engine.Endpoint {
	oldShort := ShortID(oldContainerID)
	var aliases []string
	for _, alias := range ep.Aliases {
		if alias != oldShort {
			aliases = append(aliases, alias)
		}
	}
	ep.Aliases = aliases
	return ep
}

// derivedMAC reports whether mac is the address older daemons generate for an
// endpoint from its IPv4 address: 02:42 followed by the four address bytes.
// Inspect output does not say whether an endpoint's MAC was configured or
// generated; this is the one generated form that can be recognized.
func derivedMAC(mac, ip string) bool {
	hw, err := net.ParseMAC(mac)
	v4 := net.ParseIP(ip).To4()
	return err == nil && v4 != nil && len(hw) == 6 && hw[0] == 0x02 && hw[1] == 0x42 && bytes.Equal(hw[2:], v4)
}

// rawEndpointIP returns the IPv4 address an inspected container holds on the
// named network, or "" when unknown.
func rawEndpointIP(raw map[string]any, network string) string {
	settings, _ := raw["NetworkSettings"].(map[string]any)
	networks, _ := settings["Networks"].(map[string]any)
	ep, _ := networks[network].(map[string]any)
	ip, _ := ep["IPAddress"].(string)
	return ip
}

// applyPortConfig adjusts the exposed ports, published-port bindings, and
// publish-all flag of a replacement's Config (cfg) and HostConfig (host) in place.
//
// Normally every published port is added to the exposed ports (which already
// cover the image's EXPOSE and compose "expose:" entries). But a container
// that joins another container's network namespace (network_mode: container:,
// which compose's "service:<name>" resolves to) shares that container's ports
// and may declare none of its own — the daemon rejects such a create with
// "conflicting options: port exposing/publishing and the container type network
// mode". Because the inspected container still reports the image's EXPOSE in
// Config.ExposedPorts, those must be dropped explicitly for that mode.
func applyPortConfig(cfg, host map[string]any) {
	mode, _ := host["NetworkMode"].(string)
	if strings.HasPrefix(mode, "container:") {
		delete(cfg, "ExposedPorts")
		delete(host, "PortBindings")
		host["PublishAllPorts"] = false
		return
	}
	bindings, _ := host["PortBindings"].(map[string]any)
	if len(bindings) == 0 {
		return
	}
	// A fresh map: the inspected one may be shared with the caller's Raw.
	exposed := shallowCopy(cfg["ExposedPorts"])
	for port := range bindings {
		if _, ok := exposed[port]; !ok {
			exposed[port] = map[string]any{}
		}
	}
	cfg["ExposedPorts"] = exposed
}

// buildReplacement builds the create request for a container's replacement
// from its inspect data. The body is the inspected Config and HostConfig
// passed through as-is, so every setting — including ones this code does not
// know about, from newer daemons — carries over unchanged. Only a short list
// of fields is edited:
//
//   - Config.Hostname is dropped for network mode container:, which rejects
//     it, and when it equals the old container's short ID: that is the
//     daemon's default hostname, not a user setting, and keeping it would
//     give the replacement its predecessor's ID as hostname (as "docker
//     compose up --force-recreate" does, the replacement gets a fresh
//     default). A user-set hostname is kept, also for host and none.
//   - Config.MacAddress is dropped: API 1.44+ daemons no longer report it, and
//     the endpoint settings carry the address instead (below).
//   - Config.Env and Config.Labels lose the entries inherited from the old image.
//   - Ports are adjusted by applyPortConfig.
//   - HostConfig.NetworkMode is resolved against recreated containers.
//   - HostConfig.ContainerIDFile and HostConfig.ConsoleSize are dropped: they
//     record client-side options of the original create (the ID file the CLI
//     wrote, the CLI's terminal size) that do not belong to the replacement.
//   - Each endpoint's MacAddress is carried over, so a configured address
//     (macvlan DHCP reservations, MAC-based firewall rules) survives — unless
//     it is one an older daemon derived from the endpoint's IPv4 address
//     (derivedMAC), which the replacement should get fresh for its own IP, or
//     oldKeepsRunning is set: then old and new run on the same networks at
//     the same time and must not share an address.
//
// Used by both RecreateContainer and CreateAndStartContainer. old.Raw is not
// modified, so the caller can keep using old for rollbacks.
//
// A Container without Raw (not produced by ContainerInspect) is refused: the
// typed fields hold only a handful of settings, and a replacement built from
// them would start fine without its mounts, ports or restart policy — the
// update would look successful and the old container would be removed.
func buildReplacement(ctx context.Context, cli *engine.Client, old engine.Container, recreated RecreatedContainers, oldKeepsRunning bool) (replacement, error) {
	if old.Raw == nil {
		return replacement{}, fmt.Errorf("container %s has no inspect data; refusing to recreate", ShortID(old.ID))
	}
	cfg := shallowCopy(old.Raw["Config"])
	host := shallowCopy(old.Raw["HostConfig"])

	// A container: network mode shares the other container's hostname and the
	// daemon rejects an explicit one ("conflicting options: hostname and the
	// network mode"). host and none accept a hostname and keep a user-set one.
	// The daemon's default hostname is the container's short ID; drop it so
	// the replacement gets its own instead of inheriting the old ID.
	mode, _ := host["NetworkMode"].(string)
	hostname, _ := cfg["Hostname"].(string)
	if strings.HasPrefix(mode, "container:") || hostname == ShortID(old.ID) {
		delete(cfg, "Hostname")
	}
	delete(cfg, "MacAddress")
	delete(host, "ContainerIDFile")
	delete(host, "ConsoleSize")

	// Strip labels and env inherited unchanged from the old image, so the new
	// image's own values apply to the new container. Inspect by image ID
	// (old.Image), not tag: after the pull the tag already points at the new
	// image. If the old image can't be inspected, fall back to copying the
	// merged values — recreating with frozen config beats failing the update.
	labels := old.Config.Labels
	env := old.Config.Env
	if img, err := cli.ImageInspect(ctx, old.Image); err == nil {
		labels = containerOnlyLabels(labels, img.Config.Labels)
		env = containerOnlyEnv(env, img.Config.Env)
	} else {
		log.Printf("[WARN] Could not inspect image of %s; recreating with merged image+container config: %v", ShortID(old.ID), err)
	}
	cfg["Env"] = env
	cfg["Labels"] = labels

	applyPortConfig(cfg, host)

	// Resolve network mode in case it references a container that was recreated
	host["NetworkMode"] = resolveNetworkMode(ctx, cli, mode, recreated)

	// Network settings - Docker only allows one network at creation time.
	// We connect to the first network during creation, then add others after.
	// Sort network names for deterministic ordering across runs.
	endpointsConfig := map[string]engine.Endpoint{}
	var additional []string
	endpoints := make(map[string]engine.Endpoint)
	if len(old.NetworkSettings.Networks) > 0 {
		names := make([]string, 0, len(old.NetworkSettings.Networks))
		for name, ep := range old.NetworkSettings.Networks {
			names = append(names, name)
			ep = sanitizeEndpoint(ep, old.ID)
			if oldKeepsRunning || derivedMAC(ep.MacAddress, rawEndpointIP(old.Raw, name)) {
				ep.MacAddress = ""
			}
			endpoints[name] = ep
		}
		sort.Strings(names)
		endpointsConfig[names[0]] = endpoints[names[0]]
		additional = names[1:]
	}

	body := make(map[string]any, len(cfg)+2)
	for k, v := range cfg {
		body[k] = v
	}
	body["HostConfig"] = host
	body["NetworkingConfig"] = map[string]any{"EndpointsConfig": endpointsConfig}

	return replacement{
		body:               body,
		additionalNetworks: additional,
		endpoints:          endpoints,
	}, nil
}

// warnIf logs a failed rollback or cleanup step. These steps are best-effort,
// but a silent failure hides whether the old container is back or a leftover
// remains.
func warnIf(action string, err error) {
	if err != nil {
		log.Printf("[WARN] %s failed: %v", action, err)
	}
}

// createAndConnectNetworks creates a container, connects it to additional networks,
// and starts it. On any failure the partially-created container is removed.
// Returns the new container ID.
func createAndConnectNetworks(ctx context.Context, cli *engine.Client, r replacement, name string) (string, error) {
	id, err := cli.ContainerCreate(ctx, name, r.body)
	if err != nil {
		return "", fmt.Errorf("failed to create container: %w", err)
	}

	// Connect to additional networks before starting
	for _, netName := range r.additionalNetworks {
		if err := cli.NetworkConnect(ctx, netName, id, r.endpoints[netName]); err != nil {
			rbCtx, cancel := RollbackContext(ctx)
			defer cancel()
			warnIf("Removing partially created container "+ShortID(id), cli.ContainerRemove(rbCtx, id, true))
			return "", fmt.Errorf("failed to connect container to network %s: %w", netName, err)
		}
	}

	// Start the new container
	if err := cli.ContainerStart(ctx, id); err != nil {
		rbCtx, cancel := RollbackContext(ctx)
		defer cancel()
		warnIf("Removing partially created container "+ShortID(id), cli.ContainerRemove(rbCtx, id, true))
		return "", fmt.Errorf("failed to start container %s: %w", id, err)
	}

	return id, nil
}

// RecreateContainer stops and recreates a container with the same configuration
// but with a potentially updated image. Returns the new container ID.
//
// The image must already be pulled by the caller (UpdateGroups handles this).
//
// Uses a rename-based approach to avoid data loss: the old container is stopped
// and renamed (not removed) before creating the new one. If creation fails, the
// old container is renamed back and restarted as a rollback.
// AutoRemove containers are instead recreated after Docker removes the old
// container on exit; the removed container cannot be used for rollback.
//
// The recreated parameter contains a mapping of old container IDs to new IDs
// for containers that were recreated earlier in the current update cycle.
// This is used to resolve stale network_mode references.
//
// A container without inspect data (old.Raw == nil) is refused before the
// stop, so nothing on the daemon is touched.
//
// Once the stop is requested the sequence runs to completion or rollback on
// a CommitContext: cancelling ctx (shutdown) or its deadline expiring no
// longer interrupts it. The pull, which is where an update spends its time,
// stays interruptible — it happens before this function is called.
func RecreateContainer(ctx context.Context, cli *engine.Client, old engine.Container, recreated RecreatedContainers) (string, error) {
	oldID := old.ID
	oldName := old.Name
	autoRemove := old.HostConfig.AutoRemove

	// Build the replacement before stopping: an AutoRemove container and its
	// anonymous volumes disappear on exit.
	r, err := buildReplacement(ctx, cli, old, recreated, false)
	if err != nil {
		return "", err
	}

	ctx, commit := CommitContext(ctx)
	defer commit()

	// Stop the old container. DefaultStopTimeout lets Docker use the
	// container's own StopTimeout (compose stop_grace_period) or the daemon
	// default of 10s — a hardcoded value here would cut short containers that
	// declare they need longer to shut down cleanly (e.g. databases).
	if err := cli.ContainerStop(ctx, oldID, engine.DefaultStopTimeout); err != nil && !(autoRemove && engine.IsNotFound(err)) {
		if !autoRemove {
			// The container's state is unknown (the daemon may have stopped it
			// before failing). Starting it is a no-op if it is still running
			// and brings it back if it is not; an AutoRemove container that
			// stopped is already gone.
			rbCtx, cancel := RollbackContext(ctx)
			defer cancel()
			warnIf("Restarting "+ShortID(oldID)+" after its failed stop", cli.ContainerStart(rbCtx, oldID))
		}
		return "", fmt.Errorf("failed to stop container %s: %w", oldID, err)
	}

	if autoRemove {
		// Stopping and removal are separate events. Wait until Docker has
		// released the old name before trying to create its replacement.
		// A 404 means removal already finished before the wait request.
		resp, err := cli.ContainerWait(ctx, oldID, engine.WaitConditionRemoved)
		if err != nil {
			if !engine.IsNotFound(err) {
				return "", fmt.Errorf("failed to wait for auto-remove container %s: %w", oldID, err)
			}
		} else if resp.Error != nil {
			return "", fmt.Errorf("failed to wait for auto-remove container %s: %s", oldID, resp.Error.Message)
		}

		newID, err := createAndConnectNetworks(ctx, cli, r, oldName)
		if err != nil {
			return "", fmt.Errorf("failed to replace auto-remove container %s (original removed; rollback unavailable): %w", oldID, err)
		}
		return newID, nil
	}

	// Rename old container to free up the name for the new one.
	// If creation fails we can rename it back and restart as rollback.
	tempName := oldName + "-old-" + ShortID(oldID)
	if err := cli.ContainerRename(ctx, oldID, tempName); err != nil {
		// Rename failed — try to restart the old container and bail
		rbCtx, cancel := RollbackContext(ctx)
		defer cancel()
		warnIf("Restarting "+ShortID(oldID)+" after its failed rename", cli.ContainerStart(rbCtx, oldID))
		return "", fmt.Errorf("failed to rename container %s: %w", oldID, err)
	}

	newID, err := createAndConnectNetworks(ctx, cli, r, oldName)
	if err != nil {
		// Rollback: rename old container back and restart it
		rbCtx, cancel := RollbackContext(ctx)
		defer cancel()
		rbErr := errors.Join(cli.ContainerRename(rbCtx, oldID, oldName), cli.ContainerStart(rbCtx, oldID))
		if rbErr != nil {
			// The caller's error must say the service did not come back.
			return "", fmt.Errorf("%w; rollback failed, old container %s is not running: %v", err, ShortID(oldID), rbErr)
		}
		return "", err
	}

	// New container is running — clean up old one (best-effort). Uses the
	// rollback context so the removal still happens if ctx has expired.
	rmCtx, cancel := RollbackContext(ctx)
	defer cancel()
	warnIf("Removing replaced container "+strings.TrimPrefix(tempName, "/")+" (remove it by hand)", cli.ContainerRemove(rmCtx, oldID, false))

	return newID, nil
}

// CreateAndStartContainer creates and starts a new container based on an existing container's config.
// Used for self-update where we can't stop the old container before creating the new one.
// The newName parameter specifies the name for the new container.
func CreateAndStartContainer(ctx context.Context, cli *engine.Client, old engine.Container, newName string) error {
	r, err := buildReplacement(ctx, cli, old, nil, true)
	if err != nil {
		return err
	}

	_, err = createAndConnectNetworks(ctx, cli, r, newName)
	return err
}
