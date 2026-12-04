package updater

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/fanuelsen/repull/internal/docker"
	"github.com/fanuelsen/repull/internal/engine"
	"github.com/fanuelsen/repull/internal/notify"
	sanitizepkg "github.com/fanuelsen/repull/internal/sanitize"
)

// sanitize neutralizes control and spoofing characters in strings derived
// from external sources (container names, image names, compose labels, error
// text) before logging. Notifications are additionally sanitized at the sink
// in notify.
func sanitize(s string) string {
	return sanitizepkg.String(s)
}

// groupTimeout bounds the work for a single group: pulling the image and
// recreating its containers. Generous enough for large images on slow links.
const groupTimeout = 10 * time.Minute

// checkedOptInImages tracks image IDs already checked for an image-provided
// opt-in label, so each image is inspected and warned about once per image
// version, not once per cycle. Only accessed from the single update goroutine.
var checkedOptInImages = make(map[string]bool)

// lastFailure holds the error last notified per group label, so a failure
// that repeats every cycle (registry down, image deleted upstream) is sent to
// Discord once instead of every interval. A successful run clears it. Only
// accessed from the single update goroutine.
var lastFailure = make(map[string]string)

// warnedPinned holds digest-pinned image references already warned about, so
// the warning is logged once per process. Only accessed from the single update
// goroutine.
var warnedPinned = make(map[string]bool)

// WarnImageProvidedOptIns logs a warning for each opted-in container whose
// io.repull.enable=true label is defined by the image itself. Docker merges
// image labels into container labels, so an image shipping the label enrolls
// its own containers in auto-updates — meaning the image author, not the
// operator, decided that future pushes of the tag get deployed automatically.
// The opt-in still stands (the merged label may equally have been set by the
// operator; the two are indistinguishable), but it must not happen silently.
func WarnImageProvidedOptIns(ctx context.Context, cli *engine.Client, containers []engine.Container) {
	for _, c := range containers {
		if checkedOptInImages[c.Image] {
			continue
		}
		img, err := cli.ImageInspect(ctx, c.Image)
		if err != nil {
			// Transient inspect failure: retry on the next cycle.
			continue
		}
		checkedOptInImages[c.Image] = true
		if img.Config.Labels[EnableLabel] == "true" {
			log.Printf("[WARN] Image %s sets %s=true in its own labels: the image author has opted containers using it into auto-updates. If that is not intended, override the label on the container (e.g. %s=false) or stop using the image.",
				sanitize(imageNameOf(c)), EnableLabel, EnableLabel)
		}
	}
}

// imageNameOf returns the container's image reference for display, falling
// back to the image ID when the config has no image.
func imageNameOf(c engine.Container) string {
	if c.Config.Image != "" {
		return c.Config.Image
	}
	return truncateDigest(c.Image)
}

// UpdateGroups processes each group of containers and updates them if they are
// running an outdated image. It updates one group at a time (sequential, not
// parallel) for safety. Groups are independent: a failure in one group is
// logged and reported, but the remaining groups are still processed. Returns
// the combined errors of all failed groups, or nil if every group succeeded.
// Groups are processed in sorted key order so update order and logs are
// deterministic. With cleanup enabled, replaced images are removed after a
// successful update.
func UpdateGroups(ctx context.Context, cli *engine.Client, groups map[string][]engine.Container, dryRun bool, cleanup bool, notifier *notify.Notifier) error {
	// Track containers recreated during this update cycle.
	// This is used to resolve stale network_mode references when containers
	// use network_mode: service:X (which Docker stores as container:<id>).
	recreated := make(docker.RecreatedContainers)

	var errs []error
	for _, groupKey := range slices.Sorted(maps.Keys(groups)) {
		// A group is pulled and compared as one image, but its key comes from
		// compose labels, which an image can set (Docker merges image labels)
		// to place its container in another service's group. Split by image
		// here, at the point of use, so no key can mix two images: each is
		// updated on its own and neither blocks the other.
		byImage := make(map[string][]engine.Container)
		for _, c := range groups[groupKey] {
			byImage[c.Config.Image] = append(byImage[c.Config.Image], c)
		}
		for _, image := range slices.Sorted(maps.Keys(byImage)) {
			containers := byImage[image]
			// Stop between groups on shutdown. A group whose recreation has begun
			// finishes on a committed context (see updateGroup); one still pulling
			// is aborted by the cancellation and returns an error below.
			if ctx.Err() != nil {
				log.Println("[INFO] Shutdown requested, skipping remaining groups")
				return errors.Join(errs...)
			}

			// Each group gets its own deadline so one slow group (big image, slow
			// registry, stalled daemon) cannot eat the time budget of the others.
			groupCtx, cancel := context.WithTimeout(ctx, groupTimeout)
			label := groupLabel(groupKey, containers)
			if len(byImage) > 1 {
				label += " (" + image + ")"
			}
			err := updateGroup(groupCtx, cli, label, containers, dryRun, cleanup, notifier, recreated)
			cancel()
			if err != nil {
				// Sanitize the error text as well as the group key: pull errors can
				// echo registry-controlled response bodies, and this error is logged
				// both here and by main without further escaping. Flattening %w to
				// %s loses errors.Is/As matching, which nothing relies on — the
				// joined error is only ever logged.
				errText := sanitize(err.Error())
				log.Printf("[ERROR] %s: %s — continuing with remaining groups", sanitize(label), errText)
				errs = append(errs, fmt.Errorf("%s: %s", sanitize(label), errText))
				// A shutdown that cancels a pull is not a failure worth an alert.
				if ctx.Err() == nil && lastFailure[label] != errText {
					notifier.SendError(sanitize(label), errText)
					lastFailure[label] = errText
				}
			} else {
				delete(lastFailure, label)
			}
		}
	}

	return errors.Join(errs...)
}

// updateGroup pulls the group's image and recreates any of its containers that
// are running an outdated image.
func updateGroup(ctx context.Context, cli *engine.Client, groupKey string, containers []engine.Container, dryRun bool, cleanup bool, notifier *notify.Notifier, recreated docker.RecreatedContainers) error {
	log.Printf("[INFO] Checking %s (%d container(s))", sanitize(groupKey), len(containers))

	// Get image name from first container (all containers in a group share the same image)
	imageName := containers[0].Config.Image

	// A reference pinned by digest (image@sha256:...) always resolves to the
	// same image: there is nothing to pull or update.
	if strings.Contains(imageName, "@") {
		if !warnedPinned[imageName] {
			log.Printf("[WARN] %s uses an image pinned by digest (%s) and can never be updated; pin a tag instead or remove the %s label",
				sanitize(groupKey), sanitize(imageName), EnableLabel)
			warnedPinned[imageName] = true
		}
		return nil
	}

	// Pull latest image, with credentials from Docker's config.json for
	// private registries.
	log.Printf("[INFO] Pulling image %s", sanitize(imageName))
	if err := cli.ImagePull(ctx, imageName, docker.RegistryAuthFor(imageName)); err != nil {
		return fmt.Errorf("failed to pull image %s: %w", sanitize(imageName), err)
	}

	// Resolve the image ID the tag points to after the pull
	latest, err := cli.ImageInspect(ctx, imageName)
	if err != nil {
		return fmt.Errorf("failed to inspect image %s: %w", sanitize(imageName), err)
	}
	latestID := latest.ID

	// Compare each container's image ID against the latest. Unlike comparing
	// the tag's digest before/after the pull, this detects outdated containers
	// even when the image was already pulled earlier — by a dry run, a manual
	// docker pull, or a cycle that pulled successfully but failed to recreate.
	outdated := filterOutdatedContainers(containers, latestID)
	if len(outdated) == 0 {
		log.Printf("[INFO] Already running latest image, skipping %s", sanitize(groupKey))
		return nil
	}

	oldID := outdated[0].Image
	log.Printf("[INFO] Image updated: %s -> %s", truncateDigest(oldID), truncateDigest(latestID))

	if dryRun {
		log.Printf("[DRY-RUN] Would recreate %s (%d container(s))", sanitize(groupKey), len(outdated))
		return nil
	}

	// A container an earlier group recreated as another container's network
	// dependent (network_mode: service:) no longer exists under the ID this
	// cycle's listing holds, and its replacement already runs the new image.
	// Skip it instead of failing on a stop of a removed container. Its old
	// image still counts for the cleanup below.
	var pending []engine.Container
	for _, c := range outdated {
		if newID, ok := recreated[c.ID]; ok {
			log.Printf("[INFO] Container %s already recreated this cycle as %s (network dependent), skipping",
				sanitize(strings.TrimPrefix(c.Name, "/")), docker.ShortID(newID))
			continue
		}
		pending = append(pending, c)
	}

	// From here on the group is committed: a shutdown signal or the group
	// deadline no longer interrupts it. RecreateContainer runs each stop →
	// create → start on its own committed context; finding the containers
	// that share a recreated container's network namespace and removing the
	// old image must survive the signal the same way, or the dependents would
	// stay cut off and the image would linger. The pull above, where a cycle
	// spends its time, remains interruptible.
	ctx, commit := docker.CommitContext(ctx)
	defer commit()

	// Recreate the outdated containers in the group
	if len(pending) > 0 {
		log.Printf("[INFO] Recreating %d container(s)", len(pending))
	}
	// Dependents whose recreation failed. Their rollback cannot restart them
	// (the namespace they point at is gone) and the next cycle lists only
	// running containers, so the failure must reach the operator.
	var failedDeps []string
	for _, c := range pending {
		containerName := strings.TrimPrefix(c.Name, "/")
		if containerName == "" {
			containerName = docker.ShortID(c.ID)
		}

		// Containers running a repull image need the rename-first flow: such a
		// container may be this very process, which cannot stop itself before
		// the replacement exists. The container already passed the
		// io.repull.enable=true filter, so the user has opted in.
		if isRepullInstance(c) {
			if err := updateRepullInstance(ctx, cli, c, containerName, groupKey, imageName, oldID, latestID, notifier); err != nil {
				return err
			}
			// Another repull instance was updated; this process is unaffected.
			// (A self-update never reaches this point — the process exits.)
			continue
		}

		log.Printf("[INFO] Recreating container %s", sanitize(containerName))
		newID, err := docker.RecreateContainer(ctx, cli, c, recreated)
		if err != nil {
			return fmt.Errorf("failed to recreate container %s: %w", sanitize(containerName), err)
		}
		// Track the old->new ID mapping for resolving network_mode references
		recreated[c.ID] = newID
		log.Printf("[INFO] Successfully recreated %s", sanitize(containerName))

		// Recreate containers that share this container's network namespace.
		// Their network_mode still points to the old (now dead) container ID,
		// so they've already lost connectivity — recreating them is recovery, not risk.
		deps, depErr := docker.FindNetworkDependents(ctx, cli, c.ID)
		if depErr != nil {
			log.Printf("[WARN] Failed to find network dependents of %s: %v", sanitize(containerName), depErr)
		}
		for _, dep := range deps {
			depName := strings.TrimPrefix(dep.Name, "/")
			if depName == "" {
				depName = docker.ShortID(dep.ID)
			}
			log.Printf("[INFO] Recreating network-dependent container %s", sanitize(depName))
			depNewID, depRecErr := docker.RecreateContainer(ctx, cli, dep, recreated)
			if depRecErr != nil {
				log.Printf("[ERROR] Failed to recreate network-dependent container %s: %v", sanitize(depName), depRecErr)
				failedDeps = append(failedDeps, sanitize(depName))
				continue
			}
			recreated[dep.ID] = depNewID
			log.Printf("[INFO] Successfully recreated network-dependent %s", sanitize(depName))
		}
	}

	if len(failedDeps) > 0 {
		return fmt.Errorf("updated, but failed to recreate network-dependent container(s) %s; they are stopped", strings.Join(failedDeps, ", "))
	}

	// Send success notification after all containers in group are recreated
	notifier.SendUpdate(sanitize(groupKey), sanitize(imageName), truncateDigest(oldID), truncateDigest(latestID))

	// Remove the replaced image(s) now that no container in this group uses
	// them. Not forced: if another container still uses an old image, Docker
	// refuses and we just log it. Only reached when every recreation above
	// succeeded — on a partial failure the old image stays available.
	if cleanup {
		oldImages := make(map[string]struct{})
		for _, c := range outdated {
			oldImages[c.Image] = struct{}{}
		}
		for id := range oldImages {
			if err := cli.ImageRemove(ctx, id); err != nil {
				log.Printf("[WARN] Failed to remove old image %s: %v", truncateDigest(id), err)
				continue
			}
			log.Printf("[INFO] Removed old image %s", truncateDigest(id))
		}
	}

	return nil
}

// updateRepullInstance updates a container running a repull image via the
// rename-first flow: rename the old container, start the replacement under the
// original name, then stop the old one. This order is required because the
// container may be this very process, which cannot stop itself before the
// replacement exists.
//
// If the container is this process (self-update), the function never returns:
// the ContainerStop kills us, with os.Exit(0) as a fallback. For any other
// repull instance it returns normally and the caller continues.
func updateRepullInstance(ctx context.Context, cli *engine.Client, c engine.Container, containerName, groupKey, imageName, oldID, latestID string, notifier *notify.Notifier) error {
	hostname, _ := os.Hostname()
	self := runningInContainer() && isSelfContainer(c, hostname)
	if self {
		log.Printf("[INFO] Self-update detected for %s", sanitize(containerName))
	} else {
		log.Printf("[INFO] Updating repull instance %s (not this process)", sanitize(containerName))
	}

	// Rename current container to allow new container to use the name
	tempName := containerName + "-old-" + docker.ShortID(c.ID)
	if err := cli.ContainerRename(ctx, c.ID, tempName); err != nil {
		return fmt.Errorf("failed to rename container for self-update: %w", err)
	}
	log.Printf("[INFO] Renamed %s to %s", sanitize(containerName), sanitize(tempName))

	// Create and start new container with original name
	if err := docker.CreateAndStartContainer(ctx, cli, c, containerName); err != nil {
		// Rollback: rename back to original
		log.Printf("[ERROR] Failed to create new container, rolling back: %v", err)
		rbCtx, cancel := docker.RollbackContext(ctx)
		if rnErr := cli.ContainerRename(rbCtx, c.ID, containerName); rnErr != nil {
			log.Printf("[WARN] Rollback rename of %s failed; it keeps the name %s: %v", sanitize(containerName), sanitize(tempName), rnErr)
		}
		cancel()
		return fmt.Errorf("failed to create new container for self-update: %w", err)
	}

	log.Printf("[INFO] New container started, stopping old container")
	if self {
		// Send before stopping: if the old container is this process,
		// the stop below kills us and the notification at the end of
		// the group never runs. Non-self instances are covered by the
		// group-level notification instead.
		notifier.SendUpdate(sanitize(groupKey), sanitize(imageName), truncateDigest(oldID), truncateDigest(latestID))
	}

	// Explicitly stop the old (renamed) container via the Docker API so that
	// restart: unless-stopped does not restart it. A bare os.Exit(0) is treated
	// by Docker as an unexpected exit, which triggers the restart policy.
	// ContainerStop marks the container as explicitly stopped, preventing that.
	// For a self-update, timeout=0 makes Docker SIGKILL us here — this process
	// cannot outlive the stop anyway, and execution past this point means the
	// stop failed. Another repull instance gets a normal graceful stop instead:
	// it may be mid-cycle, and killing it instantly could interrupt its own
	// update work. Uses a detached context so the stop still goes through if
	// the update's context has expired.
	stopCtx, cancel := docker.RollbackContext(ctx)
	stopTimeout := engine.DefaultStopTimeout
	if self {
		stopTimeout = 0
	}
	if err := cli.ContainerStop(stopCtx, c.ID, stopTimeout); err != nil {
		log.Printf("[WARN] Failed to stop old container: %v", err)
	}
	cancel()

	if self {
		// The stop above should have killed us; exit as a fallback so
		// the new instance takes over cleanly.
		os.Exit(0)
	}
	return nil
}

// truncateDigest shortens a digest string for logging.
// Example: sha256:abc123... -> sha256:abc123
func truncateDigest(digest string) string {
	if len(digest) > 19 {
		return digest[:19] + "..."
	}
	return digest
}

// isRepullInstance checks if the given container has the io.repull.app label,
// which is baked into the repull Docker image. This is the same approach
// Watchtower uses (com.centurylinklabs.watchtower label). It matches any
// repull instance — not necessarily the one running this process; use
// isSelfContainer to check identity.
func isRepullInstance(c engine.Container) bool {
	return c.Config.Labels["io.repull.app"] == "true"
}

// runningInContainer reports whether this process runs inside a container:
// Docker creates /.dockerenv in every container, Podman /run/.containerenv.
// Self-update must never trigger for a host binary — isSelfContainer matches
// by hostname, and a container that happens to be named like the machine's
// hostname would otherwise end with os.Exit(0) killing the host process,
// which (unlike a container) nothing restarts.
func runningInContainer() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if _, err := os.Stat("/run/.containerenv"); err == nil {
		return true
	}
	return false
}

// isSelfContainer reports whether the given container is the one this process
// is running in. Inside a container the hostname defaults to the short
// (12-character) container ID, so it is prefix-matched against the ID only when
// it is at least that long: a shorter custom `hostname:` (say "a") would
// otherwise prefix-match an unrelated container's ID and trigger a bogus
// self-update. Any hostname also matches by container name. Callers must
// additionally gate on runningInContainer — for a plain host binary the
// hostname is the machine name, which a container name could collide with.
func isSelfContainer(c engine.Container, hostname string) bool {
	if hostname == "" {
		return false
	}
	if len(hostname) >= 12 && strings.HasPrefix(c.ID, hostname) {
		return true
	}
	return strings.TrimPrefix(c.Name, "/") == hostname
}
