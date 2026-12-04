package engine

import "encoding/json"

// ContainerSummary is one entry of a container list.
type ContainerSummary struct {
	ID         string   `json:"Id"`
	Names      []string `json:"Names"`
	ImageID    string   `json:"ImageID"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
}

// ContainerConfig holds the parts of a container's Config that repull reads.
type ContainerConfig struct {
	Image    string            `json:"Image"`
	Labels   map[string]string `json:"Labels"`
	Env      []string          `json:"Env"`
	Hostname string            `json:"Hostname"`
}

// HostConfig holds the parts of a container's HostConfig that repull reads.
type HostConfig struct {
	NetworkMode string `json:"NetworkMode"`
	AutoRemove  bool   `json:"AutoRemove"`
}

// Endpoint is the user-configurable part of a network endpoint. Runtime fields
// (EndpointID, IPAddress, Gateway, ...) are deliberately absent so they are
// dropped when an inspected endpoint is decoded. MacAddress is both: the
// address configured at create time on API 1.44+ (Config.MacAddress is gone
// there), reported back as the running address, which may be generated.
type Endpoint struct {
	IPAMConfig json.RawMessage   `json:"IPAMConfig,omitempty"`
	Links      []string          `json:"Links,omitempty"`
	Aliases    []string          `json:"Aliases,omitempty"`
	MacAddress string            `json:"MacAddress,omitempty"`
	DriverOpts map[string]string `json:"DriverOpts,omitempty"`
	GwPriority int               `json:"GwPriority,omitempty"`
}

// NetworkSettings maps network names to the container's endpoint on each.
type NetworkSettings struct {
	Networks map[string]Endpoint `json:"Networks"`
}

// Container is an inspected container.
type Container struct {
	ID              string          `json:"Id"`
	Name            string          `json:"Name"`
	Image           string          `json:"Image"`
	Config          ContainerConfig `json:"Config"`
	HostConfig      HostConfig      `json:"HostConfig"`
	NetworkSettings NetworkSettings `json:"NetworkSettings"`
	// Raw is the complete inspect object (json.Number for numbers), nil when the
	// Container was not produced by ContainerInspect.
	Raw map[string]any `json:"-"`
}

// WaitResponse is the result of waiting on a container.
type WaitResponse struct {
	StatusCode int64 `json:"StatusCode"`
	Error      *struct {
		Message string `json:"Message"`
	} `json:"Error,omitempty"`
}

// WaitConditionRemoved makes ContainerWait return once the container is removed.
const WaitConditionRemoved = "removed"

// DefaultStopTimeout makes ContainerStop use the container's own stop timeout.
const DefaultStopTimeout = -1

// Image is an inspected image.
type Image struct {
	ID     string `json:"Id"`
	Config struct {
		Labels map[string]string `json:"Labels"`
		Env    []string          `json:"Env"`
	} `json:"Config"`
}
