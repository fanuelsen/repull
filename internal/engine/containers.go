package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

// ContainerList lists containers. all includes stopped ones; filters is sent
// as the daemon's JSON filter map (omitted when empty).
func (c *Client) ContainerList(ctx context.Context, all bool, filters map[string][]string) ([]ContainerSummary, error) {
	q := url.Values{}
	if all {
		q.Set("all", "1")
	}
	if len(filters) > 0 {
		b, err := json.Marshal(filters)
		if err != nil {
			return nil, fmt.Errorf("encode filters: %w", err)
		}
		q.Set("filters", string(b))
	}
	var out []ContainerSummary
	if err := c.doJSON(ctx, http.MethodGet, "/containers/json", q, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ContainerInspect returns the typed view of a container plus its complete
// inspect object in Raw, with numbers kept as json.Number so integers
// round-trip exactly.
func (c *Client) ContainerInspect(ctx context.Context, id string) (Container, error) {
	resp, err := c.do(ctx, http.MethodGet, "/containers/"+id+"/json", nil, nil, nil)
	if err != nil {
		return Container{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return Container{}, fmt.Errorf("read response: %w", err)
	}
	var ct Container
	if err := json.Unmarshal(b, &ct); err != nil {
		return Container{}, fmt.Errorf("decode response: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&ct.Raw); err != nil {
		return Container{}, fmt.Errorf("decode raw response: %w", err)
	}
	return ct, nil
}

// ContainerCreate creates a container named name from body and returns its ID.
func (c *Client) ContainerCreate(ctx context.Context, name string, body map[string]any) (string, error) {
	q := url.Values{"name": {name}}
	var out struct {
		ID string `json:"Id"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/containers/create", q, body, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// post sends a bodyless request and discards the response.
func (c *Client) post(ctx context.Context, path string, q url.Values) error {
	return c.doJSON(ctx, http.MethodPost, path, q, nil, nil)
}

// ContainerStart starts a container.
func (c *Client) ContainerStart(ctx context.Context, id string) error {
	return c.post(ctx, "/containers/"+id+"/start", nil)
}

// ContainerStop stops a container, waiting timeoutSeconds before killing it.
// A negative timeout (DefaultStopTimeout) leaves the daemon default in place.
func (c *Client) ContainerStop(ctx context.Context, id string, timeoutSeconds int) error {
	var q url.Values
	if timeoutSeconds >= 0 {
		q = url.Values{"t": {strconv.Itoa(timeoutSeconds)}}
	}
	return c.post(ctx, "/containers/"+id+"/stop", q)
}

// ContainerRename renames a container.
func (c *Client) ContainerRename(ctx context.Context, id, newName string) error {
	return c.post(ctx, "/containers/"+id+"/rename", url.Values{"name": {newName}})
}

// ContainerRemove removes a container, killing it first when force is set.
func (c *Client) ContainerRemove(ctx context.Context, id string, force bool) error {
	var q url.Values
	if force {
		q = url.Values{"force": {"1"}}
	}
	return c.doJSON(ctx, http.MethodDelete, "/containers/"+id, q, nil, nil)
}

// ContainerWait blocks until the container reaches condition (for example
// WaitConditionRemoved) and returns its exit status. Context cancellation is
// returned as the transport error.
func (c *Client) ContainerWait(ctx context.Context, id, condition string) (WaitResponse, error) {
	var out WaitResponse
	q := url.Values{"condition": {condition}}
	if err := c.doJSON(ctx, http.MethodPost, "/containers/"+id+"/wait", q, nil, &out); err != nil {
		return WaitResponse{}, err
	}
	return out, nil
}

// NetworkConnect attaches a container to a network with the given endpoint config.
func (c *Client) NetworkConnect(ctx context.Context, network, containerID string, ep Endpoint) error {
	body := struct {
		Container      string   `json:"Container"`
		EndpointConfig Endpoint `json:"EndpointConfig"`
	}{containerID, ep}
	return c.doJSON(ctx, http.MethodPost, "/networks/"+network+"/connect", nil, body, nil)
}
