package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// pullMessage is one message of the image pull progress stream.
type pullMessage struct {
	Error       string `json:"error"`
	ErrorDetail *struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
}

// ImagePull pulls ref, sending registryAuth as X-Registry-Auth when non-empty.
// The progress stream is consumed to EOF; an error reported in the stream is
// returned as "pull failed: <message>", capped like any daemon error message.
func (c *Client) ImagePull(ctx context.Context, ref, registryAuth string) error {
	name, tag := splitPullRef(ref)
	q := url.Values{"fromImage": {name}, "tag": {tag}}
	var h http.Header
	if registryAuth != "" {
		h = http.Header{"X-Registry-Auth": {registryAuth}}
	}
	resp, err := c.do(ctx, http.MethodPost, "/images/create", q, nil, h)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var m pullMessage
		if err := dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("reading pull progress: %w", err)
		}
		msg := m.Error
		if m.ErrorDetail != nil && m.ErrorDetail.Message != "" {
			msg = m.ErrorDetail.Message
		}
		if msg != "" {
			return fmt.Errorf("pull failed: %s", capMessage(msg))
		}
	}
}

// ImageInspect returns the image identified by ref.
func (c *Client) ImageInspect(ctx context.Context, ref string) (Image, error) {
	var img Image
	if err := c.doJSON(ctx, http.MethodGet, "/images/"+ref+"/json", nil, nil, &img); err != nil {
		return Image{}, err
	}
	return img, nil
}

// ImageRemove removes the image identified by ref.
func (c *Client) ImageRemove(ctx context.Context, ref string) error {
	return c.doJSON(ctx, http.MethodDelete, "/images/"+ref, nil, nil, nil)
}

// splitPullRef splits ref into the name and tag (or digest) the daemon's
// create endpoint expects. A digest after '@' wins and the name loses both tag
// and digest; otherwise the tag follows the last ':' after the last '/';
// otherwise the tag is "latest".
func splitPullRef(ref string) (name, tag string) {
	if i := strings.Index(ref, "@"); i >= 0 {
		name, tag = ref[:i], ref[i+1:]
		if j := strings.LastIndex(name, ":"); j > strings.LastIndex(name, "/") {
			name = name[:j]
		}
		return name, tag
	}
	if j := strings.LastIndex(ref, ":"); j > strings.LastIndex(ref, "/") {
		return ref[:j], ref[j+1:]
	}
	return ref, "latest"
}
