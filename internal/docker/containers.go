package docker

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/fanuelsen/repull/internal/engine"
)

// RollbackContext returns a context for rollback and cleanup operations.
// It keeps ctx's values but detaches from its cancellation, with a fresh
// 30-second timeout. Rollbacks most often run right after the update's
// context has expired (e.g. a slow pull ate the deadline) — reusing that
// dead context would make the rollback fail exactly when it matters most,
// leaving the old container stopped and renamed.
func RollbackContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

// recreateTimeout bounds one container's stop → create → start sequence. It
// has to cover the container's own stop grace period (compose
// stop_grace_period, minutes for some databases) plus the create and start.
const recreateTimeout = 10 * time.Minute

// CommitContext returns the context a recreation runs on once the old
// container's stop is requested: ctx's values, no cancellation, a fresh
// recreateTimeout deadline. The daemon finishes a stop whose request was
// abandoned, so a shutdown signal or an expired caller deadline arriving
// mid-sequence must not abort it: the old container would end up stopped
// under its original name with no replacement, invisible to the next cycle
// (which lists running containers) and — stopped through the API — not
// restarted by its restart policy, not even on reboot.
func CommitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), recreateTimeout)
}

// RecreatedContainers tracks containers that were recreated during an update cycle.
// Maps old container ID to new container ID.
type RecreatedContainers map[string]string

// ShortID returns the first 12 characters of a container ID, or the full ID if shorter.
func ShortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// looksLikeContainerID reports whether ref is shaped like a container ID: 12
// (short) to 64 (full) lowercase hex characters. Used to decide whether a
// network_mode reference may be prefix-matched against container IDs; shorter
// or non-hex refs are container names and must only match exactly.
func looksLikeContainerID(ref string) bool {
	if len(ref) < 12 || len(ref) > 64 {
		return false
	}
	for _, r := range ref {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// resolveNetworkMode checks if the network mode references another container
// and resolves it to the current container ID. This handles the case where
// Docker Compose translates "network_mode: service:name" to "container:<id>"
// and that referenced container has since been recreated with a new ID.
//
// The recreated parameter contains a mapping of old container IDs to new IDs
// for containers that were recreated in the current update cycle.
func resolveNetworkMode(ctx context.Context, cli *engine.Client, mode string, recreated RecreatedContainers) string {
	if !strings.HasPrefix(mode, "container:") {
		return mode
	}

	// Extract the container reference (could be ID or name)
	ref := strings.TrimPrefix(mode, "container:")

	// First, check if this references a container we just recreated
	if recreated != nil {
		if newID, ok := recreated[ref]; ok {
			return ("container:" + newID)
		}
		// Also check partial ID matches (Docker often uses short IDs) — but
		// only when the ref actually looks like an ID. Container names may be
		// valid hex too ("db", "cafe"), and prefix-matching a short name
		// against IDs could rewire the container into an unrelated
		// container's network namespace.
		if looksLikeContainerID(ref) {
			for oldID, newID := range recreated {
				if strings.HasPrefix(oldID, ref) || strings.HasPrefix(ref, ShortID(oldID)) {
					return ("container:" + newID)
				}
			}
		}
	}

	// Try to inspect the container by the reference
	inspect, err := cli.ContainerInspect(ctx, ref)
	if err == nil {
		// Container exists, use its current ID
		return ("container:" + inspect.ID)
	}

	// Container not found by that reference - it might be a stale ID
	// Try to find a container by searching all containers for a matching name
	// Docker names have a leading slash, so we check both with and without
	containers, err := cli.ContainerList(ctx, true, nil)
	if err != nil {
		// Can't list containers, return original mode and let it fail later
		return mode
	}

	for _, c := range containers {
		for _, name := range c.Names {
			// Docker container names have a leading slash
			cleanName := strings.TrimPrefix(name, "/")
			if cleanName == ref || name == ref {
				return ("container:" + c.ID)
			}
		}
	}

	// Couldn't resolve, return original mode
	return mode
}

// FindNetworkDependents returns all running containers whose network_mode
// references the given container ID (i.e. network_mode: container:<id>).
// This is used to find containers that will lose connectivity when the
// referenced container is recreated.
func FindNetworkDependents(ctx context.Context, cli *engine.Client, containerID string) ([]engine.Container, error) {
	containers, err := cli.ContainerList(ctx, false, map[string][]string{"status": {"running"}})
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	short := ShortID(containerID)
	var dependents []engine.Container
	for _, c := range containers {
		// The list already carries the network mode; inspect only candidates.
		if !strings.HasPrefix(c.HostConfig.NetworkMode, "container:") {
			continue
		}
		inspect, err := cli.ContainerInspect(ctx, c.ID)
		if err != nil {
			continue
		}
		mode := inspect.HostConfig.NetworkMode
		if !strings.HasPrefix(mode, "container:") {
			continue
		}
		ref := strings.TrimPrefix(mode, "container:")
		// Prefix comparisons only apply to ID-shaped refs: a name-shaped ref
		// that happens to be a hex prefix of this container's ID (e.g. "db")
		// must not mark an unrelated container as a dependent.
		if ref == containerID || (looksLikeContainerID(ref) && (strings.HasPrefix(containerID, ref) || strings.HasPrefix(ref, short))) {
			dependents = append(dependents, inspect)
		}
	}
	return dependents, nil
}

// CleanupSelfUpdateLeftovers removes containers left behind by previous
// self-updates. Self-update renames the old container and stops it, but the
// old process is killed before it can remove itself, so the new container
// does it on the next startup.
//
// A leftover is identified by the rename pattern self-update produces
// ("<name>-old-<its own short ID>"), not by the io.repull.app label alone.
// Docker merges image labels into container labels, so trusting the label
// would let any third-party image carrying io.repull.app=true get unrelated
// containers force-removed here — including, if it sorted newer, repull
// itself. The rename suffix embeds the container's own ID, which an image
// label cannot forge. The label filter remains as a cheap server-side
// pre-filter only.
//
// With removeImages set, each removed leftover's image is removed too (not
// forced; Docker refuses while another container uses it): the self-update
// that left it behind ended before its own --cleanup step could run.
//
// Returns the names of containers that were removed.
func CleanupSelfUpdateLeftovers(ctx context.Context, cli *engine.Client, removeImages bool) ([]string, error) {
	containers, err := cli.ContainerList(ctx, true, map[string][]string{"label": {"io.repull.app=true"}})
	if err != nil {
		return nil, fmt.Errorf("failed to list repull containers: %w", err)
	}

	// Inside a container the hostname defaults to the short container ID;
	// used below to make sure this process's own container is never removed.
	hostname, _ := os.Hostname()

	var removed []string
	for _, c := range containers {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		// Same rule as isSelfContainer in internal/updater: an ID prefix
		// match needs a full 12-character short ID, so a short hostname
		// cannot match an unrelated container's ID.
		if hostname != "" && ((len(hostname) >= 12 && strings.HasPrefix(c.ID, hostname)) || name == hostname) {
			continue
		}
		if !isSelfUpdateLeftover(name, c.ID) {
			continue
		}
		if err := cli.ContainerRemove(ctx, c.ID, true); err != nil {
			continue
		}
		removed = append(removed, name)
		if removeImages && c.ImageID != "" {
			if err := cli.ImageRemove(ctx, c.ImageID); err != nil {
				log.Printf("[WARN] Failed to remove old repull image %s: %v", ShortID(strings.TrimPrefix(c.ImageID, "sha256:")), err)
			}
		}
	}
	return removed, nil
}

// isSelfUpdateLeftover reports whether a container is the remnant of a
// previous self-update: its name ends in the "-old-<short ID>" suffix that
// updateRepullInstance appends on rename, where the short ID is the
// container's own. A name that is only the suffix (empty original name)
// does not count.
func isSelfUpdateLeftover(name, id string) bool {
	suffix := "-old-" + ShortID(id)
	return len(name) > len(suffix) && strings.HasSuffix(name, suffix)
}

// ListRunningContainers returns all currently running containers.
func ListRunningContainers(ctx context.Context, cli *engine.Client) ([]engine.Container, error) {
	containers, err := cli.ContainerList(ctx, false, map[string][]string{"status": {"running"}})
	if err != nil {
		return nil, err
	}

	// Get full container details. A container can exit between the list and
	// the inspect calls — skip it instead of failing the whole update cycle.
	var detailed []engine.Container
	for _, c := range containers {
		inspect, err := cli.ContainerInspect(ctx, c.ID)
		if err != nil {
			log.Printf("[WARN] Skipping container %s: inspect failed: %v", ShortID(c.ID), err)
			continue
		}
		detailed = append(detailed, inspect)
	}

	return detailed, nil
}

// containerOnlyLabels returns the labels a container was given at creation,
// dropping those it inherited unchanged from its image. Docker merges image
// labels into the container config at create time; copying the merged map
// onto a new container would freeze the old image's labels as container-level
// settings, permanently overriding whatever the new image ships — including
// an io.repull.enable opt-in the new image no longer carries. Labels the user
// set (absent from the image, or overriding it with a different value) are kept.
func containerOnlyLabels(merged, imageLabels map[string]string) map[string]string {
	if len(merged) == 0 || len(imageLabels) == 0 {
		return merged
	}
	out := make(map[string]string, len(merged))
	for k, v := range merged {
		if iv, ok := imageLabels[k]; ok && iv == v {
			continue
		}
		out[k] = v
	}
	return out
}

// containerOnlyEnv returns the env entries a container was given at creation,
// dropping those it inherited unchanged from its image — same rationale as
// containerOnlyLabels: the new image's own ENV defaults (PATH, version
// variables) must apply to the new container instead of the old image's.
func containerOnlyEnv(merged, imageEnv []string) []string {
	if len(merged) == 0 || len(imageEnv) == 0 {
		return merged
	}
	fromImage := make(map[string]struct{}, len(imageEnv))
	for _, e := range imageEnv {
		fromImage[e] = struct{}{}
	}
	var out []string
	for _, e := range merged {
		if _, ok := fromImage[e]; ok {
			continue
		}
		out = append(out, e)
	}
	return out
}
