package updater

import (
	"github.com/fanuelsen/repull/internal/engine"
)

const (
	// EnableLabel is the label that must be set to "true" for a container to be auto-updated
	EnableLabel = "io.repull.enable"
)

// FilterOptedInContainers returns only containers that have the io.repull.enable=true label.
func FilterOptedInContainers(containers []engine.Container) []engine.Container {
	var filtered []engine.Container

	for _, c := range containers {
		if c.Config.Labels[EnableLabel] == "true" {
			filtered = append(filtered, c)
		}
	}

	return filtered
}

// filterOutdatedContainers returns the containers whose image ID differs from
// latestID, i.e. containers not running the image their tag currently points to.
func filterOutdatedContainers(containers []engine.Container, latestID string) []engine.Container {
	var outdated []engine.Container

	for _, c := range containers {
		if c.Image != latestID {
			outdated = append(outdated, c)
		}
	}

	return outdated
}
