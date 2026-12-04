// Package engine is a minimal stdlib client for the Docker Engine HTTP API.
package engine

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	// PreferredAPIVersion is the highest Engine API version requested. It
	// matches the ceiling of the Docker SDK (v28.5.2) this client replaced, so
	// fields a modern daemon returns in inspect (VolumeOptions.Subpath, image
	// mounts) are accepted when sent back on create. Ping negotiates down to
	// the daemon's version when the daemon is older.
	PreferredAPIVersion = "1.51"
	// DefaultHost is the Docker daemon address used when DOCKER_HOST is unset.
	DefaultHost = "unix:///var/run/docker.sock"

	// unixHostHeader is the dummy Host header sent over unix sockets.
	unixHostHeader = "api.moby.localhost"
	errBodyLimit   = 4096
	// A daemon error message longer than errMsgLimit bytes is cut in the
	// middle: errMsgHead bytes from the start, errMsgGap, and the end. The
	// end is kept because that is where the cause is ("...: authorization
	// failed: no basic auth credentials"), after an image reference or URL
	// of any length.
	errMsgLimit = 400
	errMsgHead  = 150
	errMsgGap   = " … "
)

// Client talks to a Docker Engine over HTTP.
type Client struct {
	hc      *http.Client
	base    string // scheme://host without trailing slash
	unix    bool
	version string
	pinned  bool // version fixed via DOCKER_API_VERSION; skip negotiation
}

// New builds a client for host ("unix:///path" or "tcp://host:port" /
// "http(s)://host:port") using rt (nil = default transport for that host).
// The API version starts at PreferredAPIVersion.
func New(host string, rt http.RoundTripper) (*Client, error) {
	return newClient(host, rt, nil)
}

func newClient(host string, rt http.RoundTripper, tlsCfg *tls.Config) (*Client, error) {
	u, err := url.Parse(host)
	if err != nil {
		return nil, fmt.Errorf("invalid DOCKER_HOST %q: %w", host, err)
	}
	c := &Client{version: PreferredAPIVersion}
	var dial func(ctx context.Context, network, addr string) (net.Conn, error)
	switch u.Scheme {
	case "unix":
		if u.Path == "" {
			return nil, fmt.Errorf("invalid DOCKER_HOST %q: missing socket path", host)
		}
		c.unix = true
		c.base = "http://" + unixHostHeader
		path := u.Path
		dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
	case "tcp", "http", "https":
		if u.Host == "" {
			return nil, fmt.Errorf("invalid DOCKER_HOST %q: missing host", host)
		}
		scheme := "http"
		if u.Scheme == "https" || tlsCfg != nil {
			scheme = "https"
		}
		c.base = scheme + "://" + u.Host
	default:
		return nil, fmt.Errorf("unsupported DOCKER_HOST scheme %q (use unix:// or tcp://)", u.Scheme)
	}
	if rt == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		// A daemon address is never reached through an HTTP proxy.
		tr.Proxy = nil
		if dial != nil {
			tr.DialContext = dial
		}
		if tlsCfg != nil {
			tr.TLSClientConfig = tlsCfg
		}
		rt = tr
	}
	// A Docker daemon never redirects. Following one would forward the
	// X-Registry-Auth credentials to whatever host a broken proxy names.
	c.hc = &http.Client{Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("docker API: unexpected redirect")
	}}
	return c, nil
}

// NewFromEnv reads DOCKER_HOST, DOCKER_CERT_PATH and DOCKER_API_VERSION.
// DOCKER_HOST must be unix:// or tcp://; http:// and https:// are refused,
// since they would bypass the plaintext warning and the DOCKER_CERT_PATH
// client certificate.
func NewFromEnv() (*Client, error) {
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		host = DefaultHost
	}
	u, err := url.Parse(host)
	if err != nil {
		return nil, fmt.Errorf("invalid DOCKER_HOST %q: %w", host, err)
	}
	if u.Scheme != "unix" && u.Scheme != "tcp" {
		return nil, fmt.Errorf("unsupported DOCKER_HOST scheme %q (use unix:// or tcp://)", u.Scheme)
	}
	var tlsCfg *tls.Config
	if dir := os.Getenv("DOCKER_CERT_PATH"); dir != "" && u.Scheme == "tcp" {
		cfg, err := loadTLS(dir)
		if err != nil {
			return nil, err
		}
		tlsCfg = cfg
	}
	c, err := newClient(host, nil, tlsCfg)
	if err != nil {
		return nil, err
	}
	if v := os.Getenv("DOCKER_API_VERSION"); v != "" {
		c.version = v
		c.pinned = true
	}
	return c, nil
}

// loadTLS builds a client TLS config from ca.pem, cert.pem and key.pem in dir.
// The server certificate is always verified.
func loadTLS(dir string) (*tls.Config, error) {
	caPath := filepath.Join(dir, "ca.pem")
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("read CA %s: %w", caPath, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("no certificates found in %s", caPath)
	}
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("read client certificate %s: %w", certPath, err)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read client key %s: %w", keyPath, err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load client key pair %s, %s: %w", certPath, keyPath, err)
	}
	return &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}, nil
}

// Close releases idle connections held by the default transport.
func (c *Client) Close() error {
	if tr, ok := c.hc.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	return nil
}

// APIVersion returns the API version currently used for requests.
func (c *Client) APIVersion() string { return c.version }

// Ping does HEAD /_ping and negotiates the API version downward. If HEAD
// fails or returns a non-2xx status (some proxies allow only GET), it retries
// once with GET. It returns the daemon's reported API version; a missing or
// unparseable version leaves the current one in place.
func (c *Client) Ping(ctx context.Context) (string, error) {
	h, err := c.ping(ctx, http.MethodHead)
	if err != nil {
		if h, err = c.ping(ctx, http.MethodGet); err != nil {
			return "", err
		}
	}
	daemon := h.Get("Api-Version")
	if !c.pinned && versionLess(daemon, c.version) {
		c.version = daemon
	}
	return daemon, nil
}

// ping sends one unversioned /_ping request and returns its headers. The
// body is discarded; a non-2xx status is an error.
func (c *Client) ping(ctx context.Context, method string) (http.Header, error) {
	resp, err := c.roundTrip(ctx, method, "/_ping", nil, nil, nil, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, errBodyLimit))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &Error{Status: resp.StatusCode, Message: resp.Status}
	}
	return resp.Header, nil
}

// versionLess reports whether a and b both parse as major.minor and a < b.
func versionLess(a, b string) bool {
	var am, an, bm, bn int
	if _, err := fmt.Sscanf(a, "%d.%d", &am, &an); err != nil {
		return false
	}
	if _, err := fmt.Sscanf(b, "%d.%d", &bm, &bn); err != nil {
		return false
	}
	return am < bm || (am == bm && an < bn)
}

// Error is an error response from the Docker daemon.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("docker API: %d %s", e.Status, e.Message) }

// IsNotFound reports whether err is a daemon 404 response.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// do sends a versioned request. On status >= 400 it returns *Error; on
// success the caller owns resp.Body.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any, header http.Header) (*http.Response, error) {
	return c.roundTrip(ctx, method, path, query, body, header, true)
}

func (c *Client) roundTrip(ctx context.Context, method, path string, query url.Values, body any, header http.Header, versioned bool) (*http.Response, error) {
	u := c.base
	if versioned {
		u += "/v" + c.version
	}
	u += path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode request body: %w", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.unix {
		req.Host = unixHostHeader
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, readError(resp)
	}
	return resp, nil
}

func readError(resp *http.Response) *Error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, errBodyLimit))
	var payload struct {
		Message string `json:"message"`
	}
	msg := strings.TrimSpace(string(raw))
	if json.Unmarshal(raw, &payload) == nil && payload.Message != "" {
		msg = payload.Message
	}
	return &Error{Status: resp.StatusCode, Message: capMessage(msg)}
}

// capMessage returns s cut to at most errMsgLimit bytes, dropping the middle.
// Both cuts back off to a rune boundary so a multi-byte character is never
// split.
func capMessage(s string) string {
	if len(s) <= errMsgLimit {
		return s
	}
	head := errMsgHead
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	tail := len(s) - (errMsgLimit - errMsgHead - len(errMsgGap))
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	return s[:head] + errMsgGap + s[tail:]
}

// doJSON calls do, decodes the response into out when out != nil, and always
// closes the body.
func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, body, out any) error {
	resp, err := c.do(ctx, method, path, query, body, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}
