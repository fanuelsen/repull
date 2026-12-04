package updater

import (
	"fmt"
	"strings"

	"github.com/fanuelsen/repull/internal/engine"
)

const (
	// ComposeProjectLabel is the label set by Docker Compose for the project name
	ComposeProjectLabel = "com.docker.compose.project"
	// ComposeServiceLabel is the label set by Docker Compose for the service name
	ComposeServiceLabel = "com.docker.compose.service"

	standalonePrefix = "standalone:"
)

// GroupByComposeService groups containers by their compose project and service.
// Containers managed by Docker Compose are grouped together by project:service.
// Standalone containers (without compose labels) are grouped individually.
//
// Returns a map where:
// - Key format for compose containers: "project:service"
// - Key format for standalone containers: "standalone:containerID"
func GroupByComposeService(containers []engine.Container) map[string][]engine.Container {
	groups := make(map[string][]engine.Container)

	for _, c := range containers {
		key := getGroupKey(c)
		groups[key] = append(groups[key], c)
	}

	return groups
}

// getGroupKey returns the group key for a container based on its labels.
func getGroupKey(c engine.Container) string {
	project, hasProject := c.Config.Labels[ComposeProjectLabel]
	service, hasService := c.Config.Labels[ComposeServiceLabel]

	// If both compose labels exist, group by project:service
	if hasProject && hasService && project != "" && service != "" {
		return fmt.Sprintf("%s:%s", project, service)
	}

	// Otherwise, treat as standalone
	return standalonePrefix + c.ID
}

// groupLabel returns the name a group is logged and notified under. A compose
// key is already readable. A standalone key carries the full container ID,
// which keeps it unique and the group order stable, but is noise in a log
// line; it is shown as the container name instead.
func groupLabel(key string, containers []engine.Container) string {
	if len(containers) == 1 && key == standalonePrefix+containers[0].ID {
		if name := strings.TrimPrefix(containers[0].Name, "/"); name != "" {
			return standalonePrefix + name
		}
	}
	return key
}
