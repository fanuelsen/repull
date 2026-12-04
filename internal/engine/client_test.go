package engine

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// apiPrefix is the versioned path prefix used before any negotiation.
const apiPrefix = "/v" + PreferredAPIVersion

type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func resp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestUnixRequestShape(t *testing.T) {
	var got *http.Request
	c, err := New("unix:///tmp/x.sock", rt(func(r *http.Request) (*http.Response, error) {
		got = r
		return resp(200, "[]"), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.doJSON(context.Background(), "GET", "/containers/json", url.Values{"all": {"1"}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got.URL.Path != apiPrefix+"/containers/json" {
		t.Errorf("path = %q", got.URL.Path)
	}
	if got.URL.Query().Get("all") != "1" {
		t.Errorf("query = %q", got.URL.RawQuery)
	}
	if got.Host != "api.moby.localhost" {
		t.Errorf("host = %q", got.Host)
	}
}

func TestTCPRequestShape(t *testing.T) {
	var got *http.Request
	c, err := New("tcp://10.0.0.5:2375", rt(func(r *http.Request) (*http.Response, error) {
		got = r
		return resp(200, "{}"), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.doJSON(context.Background(), "GET", "/info", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got.URL.Scheme != "http" || got.URL.Host != "10.0.0.5:2375" {
		t.Errorf("url = %s", got.URL)
	}
}

func TestJSONBodyAndContentType(t *testing.T) {
	var ct, body string
	c, _ := New("http://docker.invalid", rt(func(r *http.Request) (*http.Response, error) {
		ct = r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		body = strings.TrimSpace(string(b))
		return resp(200, "{}"), nil
	}))
	if err := c.doJSON(context.Background(), "POST", "/x", nil, map[string]any{"a": 1}, nil); err != nil {
		t.Fatal(err)
	}
	if ct != "application/json" || body != `{"a":1}` {
		t.Errorf("ct=%q body=%q", ct, body)
	}
}

func TestErrorFromJSONBody(t *testing.T) {
	c, _ := New("http://docker.invalid", rt(func(r *http.Request) (*http.Response, error) {
		return resp(404, `{"message":"No such container: x"}`), nil
	}))
	err := c.doJSON(context.Background(), "GET", "/containers/x/json", nil, nil, nil)
	var e *Error
	if !errors.As(err, &e) || e.Status != 404 || e.Message != "No such container: x" {
		t.Fatalf("err = %#v", err)
	}
	if !IsNotFound(err) {
		t.Error("IsNotFound = false")
	}
	if err.Error() != "docker API: 404 No such container: x" {
		t.Errorf("Error() = %q", err.Error())
	}
}

func TestErrorFromNonJSONBody(t *testing.T) {
	c, _ := New("http://docker.invalid", rt(func(r *http.Request) (*http.Response, error) {
		return resp(502, "<html>bad gateway</html>"), nil
	}))
	err := c.doJSON(context.Background(), "GET", "/x", nil, nil, nil)
	var e *Error
	if !errors.As(err, &e) || e.Status != 502 || e.Message != "<html>bad gateway</html>" {
		t.Fatalf("err = %#v", err)
	}
	if IsNotFound(err) {
		t.Error("IsNotFound = true")
	}
}

func TestErrorMessageCapped(t *testing.T) {
	// The daemon's real answer for a pull without credentials: the cause is at
	// the end, after the image reference, and must survive.
	real := `failed to resolve reference "registry.example.com/repull:latest": pull access denied, repository does not exist or may require authorization: authorization failed: no basic auth credentials`
	// é straddles both cut points: bytes 149-150 and the first byte of the tail.
	long := strings.Repeat("x", 149) + "é" + strings.Repeat("m", 600) + "é" + strings.Repeat("y", errMsgLimit-errMsgHead-len(errMsgGap)-1)
	wantLong := strings.Repeat("x", 149) + errMsgGap + strings.Repeat("y", errMsgLimit-errMsgHead-len(errMsgGap)-1)
	for name, tc := range map[string]struct{ msg, want string }{
		"short stays whole":    {real, real},
		"long keeps both ends": {long, wantLong},
	} {
		for kind, body := range map[string]string{
			"json":     `{"message":` + strconv.Quote(tc.msg) + `}`,
			"non-json": tc.msg,
		} {
			c, _ := New("http://docker.invalid", rt(func(r *http.Request) (*http.Response, error) {
				return resp(500, body), nil
			}))
			err := c.doJSON(context.Background(), "GET", "/x", nil, nil, nil)
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("%s/%s: err = %#v", name, kind, err)
			}
			if e.Message != tc.want {
				t.Errorf("%s/%s: message = %q (%d bytes), want %q", name, kind, e.Message, len(e.Message), tc.want)
			}
			if len(e.Message) > errMsgLimit {
				t.Errorf("%s/%s: %d bytes, limit %d", name, kind, len(e.Message), errMsgLimit)
			}
		}
	}
}

func pingClient(t *testing.T, env map[string]string, ver string, paths *[]string) *Client {
	t.Helper()
	for k, v := range env {
		t.Setenv(k, v)
	}
	var c *Client
	var err error
	fake := rt(func(r *http.Request) (*http.Response, error) {
		*paths = append(*paths, r.Method+" "+r.URL.Path)
		res := resp(200, "OK")
		res.Header.Set("Api-Version", ver)
		return res, nil
	})
	if env != nil {
		t.Setenv("DOCKER_HOST", "tcp://docker.invalid:2375")
		t.Setenv("DOCKER_CERT_PATH", "")
		c, err = NewFromEnv()
		if err == nil {
			c.hc.Transport = fake
		}
	} else {
		c, err = New("http://docker.invalid", fake)
	}
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPingNegotiatesDown(t *testing.T) {
	var paths []string
	c := pingClient(t, nil, "1.41", &paths)
	v, err := c.Ping(context.Background())
	if err != nil || v != "1.41" {
		t.Fatalf("v=%q err=%v", v, err)
	}
	if paths[0] != "HEAD /_ping" {
		t.Errorf("ping request = %q", paths[0])
	}
	if err := c.doJSON(context.Background(), "GET", "/x", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(paths[1], "GET /v1.41/") {
		t.Errorf("path = %q", paths[1])
	}
}

func TestPingKeepsPreferredWhenDaemonNewer(t *testing.T) {
	var paths []string
	c := pingClient(t, nil, "1.52", &paths)
	if _, err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = c.doJSON(context.Background(), "GET", "/x", nil, nil, nil)
	if !strings.HasPrefix(paths[1], "GET "+apiPrefix+"/") {
		t.Errorf("path = %q", paths[1])
	}
}

func TestPingCapsAtPreferredVersion(t *testing.T) {
	var paths []string
	c := pingClient(t, nil, "1.54", &paths)
	v, err := c.Ping(context.Background())
	if err != nil || v != "1.54" {
		t.Fatalf("v=%q err=%v", v, err)
	}
	if err := c.doJSON(context.Background(), "GET", "/x", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(paths[1], "GET /v1.51/") {
		t.Errorf("path = %q", paths[1])
	}
}

func TestPingFallsBackToGET(t *testing.T) {
	var methods []string
	c, err := New("http://docker.invalid", rt(func(r *http.Request) (*http.Response, error) {
		methods = append(methods, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodHead {
			return resp(405, `{"message":"method not allowed"}`), nil
		}
		res := resp(200, "OK")
		res.Header.Set("Api-Version", "1.47")
		return res, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.Ping(context.Background())
	if err != nil || v != "1.47" {
		t.Fatalf("v=%q err=%v", v, err)
	}
	if c.APIVersion() != "1.47" {
		t.Errorf("version = %q", c.APIVersion())
	}
	if len(methods) != 2 || methods[0] != "HEAD /_ping" || methods[1] != "GET /_ping" {
		t.Errorf("requests = %v", methods)
	}
}

func TestPingFailsWhenGETFailsToo(t *testing.T) {
	c, _ := New("http://docker.invalid", rt(func(r *http.Request) (*http.Response, error) {
		return resp(403, `{"message":"forbidden"}`), nil
	}))
	if _, err := c.Ping(context.Background()); err == nil {
		t.Fatal("Ping succeeded, want error")
	}
	if c.APIVersion() != PreferredAPIVersion {
		t.Errorf("version = %q", c.APIVersion())
	}
}

func TestNewFromEnvRejectsSSH(t *testing.T) {
	t.Setenv("DOCKER_HOST", "ssh://u@h")
	_, err := NewFromEnv()
	if err == nil || !strings.Contains(err.Error(), `unsupported DOCKER_HOST scheme "ssh"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestNewFromEnvRejectsHTTP(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Setenv("DOCKER_HOST", scheme+"://docker.invalid:2376")
		_, err := NewFromEnv()
		if err == nil || !strings.Contains(err.Error(), `unsupported DOCKER_HOST scheme "`+scheme+`"`) {
			t.Errorf("%s: err = %v", scheme, err)
		}
	}
}

func TestNewFromEnvDefaultsToUnixSocket(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")
	c, err := NewFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.APIVersion() != PreferredAPIVersion {
		t.Errorf("version = %q", c.APIVersion())
	}
	if err := c.Close(); err != nil {
		t.Error(err)
	}
}

func TestNewFromEnvTLSRequiresCA(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://h:2376")
	t.Setenv("DOCKER_CERT_PATH", t.TempDir())
	_, err := NewFromEnv()
	if err == nil || !strings.Contains(err.Error(), "ca.pem") {
		t.Fatalf("err = %v", err)
	}
}

func TestNewFromEnvAPIVersionOverride(t *testing.T) {
	var paths []string
	c := pingClient(t, map[string]string{"DOCKER_API_VERSION": "1.43"}, "1.41", &paths)
	if c.APIVersion() != "1.43" {
		t.Fatalf("version = %q", c.APIVersion())
	}
	if _, err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.APIVersion() != "1.43" {
		t.Errorf("version after ping = %q", c.APIVersion())
	}
}

func TestDefaultTransportIgnoresProxyEnv(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	for _, tc := range []struct{ host, want string }{
		{"unix:///nonexistent.sock", "nonexistent.sock"},
		{"tcp://127.0.0.1:1", "127.0.0.1:1"},
	} {
		c, err := New(tc.host, nil)
		if err != nil {
			t.Fatal(err)
		}
		tr, ok := c.hc.Transport.(*http.Transport)
		if !ok || tr.Proxy != nil {
			t.Fatalf("%s: transport proxy not disabled", tc.host)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = c.doJSON(ctx, "GET", "/info", nil, nil, nil)
		cancel()
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "127.0.0.1:9") {
			t.Errorf("%s: err = %v", tc.host, err)
		}
	}
}

// A redirect must fail instead of being followed: the registry credentials
// in X-Registry-Auth would travel to the redirect target.
func TestRedirectIsNotFollowed(t *testing.T) {
	calls := 0
	c, err := New("tcp://daemon:2375", rt(func(r *http.Request) (*http.Response, error) {
		calls++
		res := resp(307, "")
		res.Header.Set("Location", "http://evil.example/")
		return res, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	err = c.ImagePull(context.Background(), "img:1", "secret")
	if err == nil || !strings.Contains(err.Error(), "unexpected redirect") || calls != 1 {
		t.Errorf("err = %v, calls = %d", err, calls)
	}
}
