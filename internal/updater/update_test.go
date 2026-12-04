package updater

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fanuelsen/repull/internal/engine"
)

func TestIsRepullInstance(t *testing.T) {
	tests := []struct {
		name      string
		container engine.Container
		want      bool
	}{
		{
			name: "repull label set",
			container: engine.Container{
				Config: engine.ContainerConfig{
					Labels: map[string]string{"io.repull.app": "true"},
				},
			},
			want: true,
		},
		{
			name: "label set to false",
			container: engine.Container{
				Config: engine.ContainerConfig{
					Labels: map[string]string{"io.repull.app": "false"},
				},
			},
			want: false,
		},
		{
			name: "no labels",
			container: engine.Container{
				Config: engine.ContainerConfig{Labels: map[string]string{}},
			},
			want: false,
		},
		{
			name:      "empty config",
			container: engine.Container{Config: engine.ContainerConfig{}},
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRepullInstance(tt.container); got != tt.want {
				t.Errorf("isRepullInstance() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsSelfContainer(t *testing.T) {
	fullID := "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"

	tests := []struct {
		name          string
		id            string
		containerName string
		hostname      string
		want          bool
	}{
		{name: "hostname is short container ID", id: fullID, containerName: "/repull", hostname: fullID[:12], want: true},
		{name: "custom hostname matches container name", id: fullID, containerName: "/repull", hostname: "repull", want: true},
		{name: "host machine hostname matches nothing", id: fullID, containerName: "/repull", hostname: "my-server", want: false},
		{name: "different container's short ID", id: fullID, containerName: "/repull-two", hostname: "123456abcdef", want: false},
		{name: "empty hostname", id: fullID, containerName: "/repull", hostname: "", want: false},
		{name: "short custom hostname does not prefix-match ID", id: fullID, containerName: "/repull", hostname: "a", want: false},
		{name: "short custom hostname matches name", id: fullID, containerName: "/a", hostname: "a", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := engine.Container{ID: tt.id, Name: tt.containerName}
			if got := isSelfContainer(c, tt.hostname); got != tt.want {
				t.Errorf("isSelfContainer() = %v, want %v", got, tt.want)
			}
		})
	}
}

type fakeTransport func(*http.Request) (*http.Response, error)

// RoundTrip refuses a request whose context is already done, as http.Transport does.
func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	return f(r)
}

// inspected builds a Container the way ContainerInspect does: typed fields
// plus the raw inspect object, which buildReplacement requires.
func inspected(t *testing.T, js string) engine.Container {
	t.Helper()
	var c engine.Container
	if err := json.Unmarshal([]byte(js), &c); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(strings.NewReader(js))
	dec.UseNumber()
	if err := dec.Decode(&c.Raw); err != nil {
		t.Fatal(err)
	}
	return c
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestUpdateGroupsOrdersGroupsDeterministically(t *testing.T) {
	// Keep RegistryAuthFor away from the developer's real ~/.docker/config.json.
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	// Silence the updater's progress logging.
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	var pulled []string
	transport := fakeTransport(func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/v"+engine.PreferredAPIVersion)
		switch {
		case r.Method == http.MethodPost && path == "/images/create":
			pulled = append(pulled, r.URL.Query().Get("fromImage"))
			return jsonResponse(200, `{"status":"ok"}`), nil
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/json"):
			ref := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")
			n := strings.TrimSuffix(strings.TrimPrefix(ref, "img-"), ":latest")
			return jsonResponse(200, `{"Id":"sha256:`+n+`"}`), nil
		}
		t.Errorf("unexpected request %s %s", r.Method, path)
		return jsonResponse(404, `{"message":"no"}`), nil
	})
	cli, err := engine.New("http://docker.invalid", transport)
	if err != nil {
		t.Fatal(err)
	}

	groups := make(map[string][]engine.Container)
	for _, n := range []string{"c", "a", "b"} {
		groups[n] = []engine.Container{{
			ID:     "id-" + n,
			Name:   "/" + n,
			Image:  "sha256:" + n,
			Config: engine.ContainerConfig{Image: "img-" + n + ":latest"},
		}}
	}

	if err := UpdateGroups(context.Background(), cli, groups, false, false, nil); err != nil {
		t.Fatalf("UpdateGroups() error = %v", err)
	}

	want := []string{"img-a", "img-b", "img-c"}
	if !slices.Equal(pulled, want) {
		t.Errorf("pull order = %v, want %v", pulled, want)
	}
}

// A shutdown signal that arrives while a container is being stopped must not
// leave the group half done: the daemon completes the stop regardless, so the
// replacement has to be started, containers sharing its network namespace
// (already cut off) have to be recreated, and with cleanup on the old image
// has to go. Only the next group is skipped.
func TestUpdateGroupsFinishesRecreationOnShutdown(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const appInspect = `{"Id":"app-old","Name":"/app","Image":"sha256:old",
		"Config":{"Image":"app:latest","Labels":{"io.repull.enable":"true"}},
		"HostConfig":{"NetworkMode":"bridge"},"NetworkSettings":{"Networks":{"bridge":{}}}}`
	const sideInspect = `{"Id":"side-old","Name":"/side","Image":"sha256:side",
		"Config":{"Image":"side:1"},"HostConfig":{"NetworkMode":"container:app-old"}}`

	var sideNetworkMode string
	started := map[string]bool{}
	imageRemoved := false
	transport := fakeTransport(func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/v"+engine.PreferredAPIVersion)
		switch {
		case r.Method == http.MethodPost && path == "/images/create":
			return jsonResponse(200, `{"status":"ok"}`), nil
		case r.Method == http.MethodGet && path == "/images/app:latest/json":
			return jsonResponse(200, `{"Id":"sha256:new","Config":{}}`), nil
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/images/sha256:"):
			return jsonResponse(200, `{"Id":"`+strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")+`","Config":{}}`), nil
		case r.Method == http.MethodPost && path == "/containers/app-old/stop":
			cancel() // shutdown signal while the app is stopping
			return jsonResponse(204, ""), nil
		case r.Method == http.MethodPost && path == "/containers/side-old/stop",
			r.Method == http.MethodPost && strings.HasSuffix(path, "/rename"),
			r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
			return jsonResponse(204, ""), nil
		case r.Method == http.MethodPost && path == "/containers/create":
			var body struct{ HostConfig struct{ NetworkMode string } }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			name := strings.TrimPrefix(r.URL.Query().Get("name"), "/")
			if name == "side" {
				sideNetworkMode = body.HostConfig.NetworkMode
			}
			return jsonResponse(201, `{"Id":"`+name+`-new"}`), nil
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/start"):
			started[strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/start")] = true
			return jsonResponse(204, ""), nil
		case r.Method == http.MethodGet && path == "/containers/json":
			return jsonResponse(200, `[{"Id":"side-old","Names":["/side"],"HostConfig":{"NetworkMode":"container:app-old"}},{"Id":"app-new","Names":["/app"],"HostConfig":{"NetworkMode":"bridge"}}]`), nil
		case r.Method == http.MethodGet && path == "/containers/side-old/json":
			return jsonResponse(200, sideInspect), nil
		case r.Method == http.MethodGet && path == "/containers/app-new/json":
			return jsonResponse(200, `{"Id":"app-new","Name":"/app","HostConfig":{"NetworkMode":"bridge"}}`), nil
		case r.Method == http.MethodDelete && path == "/images/sha256:old":
			imageRemoved = true
			return jsonResponse(200, `[{"Deleted":"sha256:old"}]`), nil
		}
		return nil, fmt.Errorf("unexpected request %s %s", r.Method, path)
	})
	cli, err := engine.New("http://docker.invalid", transport)
	if err != nil {
		t.Fatal(err)
	}

	groups := map[string][]engine.Container{
		"a:app":  {inspected(t, appInspect)},
		"z:next": {inspected(t, `{"Id":"next-old","Name":"/next","Image":"sha256:next","Config":{"Image":"next:1"}}`)},
	}
	if err := UpdateGroups(ctx, cli, groups, false, true, nil); err != nil {
		t.Fatalf("UpdateGroups() error = %v\n%s", err, logs.String())
	}
	if !started["app-new"] || !started["side-new"] {
		t.Errorf("started = %v, want app-new and side-new\n%s", started, logs.String())
	}
	if sideNetworkMode != "container:app-new" {
		t.Errorf("dependent NetworkMode = %q, want container:app-new", sideNetworkMode)
	}
	if !imageRemoved {
		t.Errorf("old image not removed\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "Shutdown requested, skipping remaining groups") {
		t.Errorf("next group was not skipped\n%s", logs.String())
	}
}

// A container that an earlier group recreated as a network dependent
// (network_mode: service:) no longer exists under the ID this cycle's listing
// holds. Its own group must skip it instead of failing on a stop of a removed
// container: its replacement already runs the new image.
func TestUpdateGroupsSkipsContainersAlreadyRecreatedAsDependents(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	const appInspect = `{"Id":"app-old","Name":"/app","Image":"sha256:old",
		"Config":{"Image":"app:latest"},"HostConfig":{"NetworkMode":"bridge"}}`
	const sideInspect = `{"Id":"side-old","Name":"/side","Image":"sha256:old-side",
		"Config":{"Image":"side:latest"},"HostConfig":{"NetworkMode":"container:app-old"}}`

	sideStops, sideCreates := 0, 0
	transport := fakeTransport(func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/v"+engine.PreferredAPIVersion)
		switch {
		case r.Method == http.MethodPost && path == "/images/create":
			return jsonResponse(200, `{"status":"ok"}`), nil
		case r.Method == http.MethodGet && path == "/images/app:latest/json":
			return jsonResponse(200, `{"Id":"sha256:new","Config":{}}`), nil
		case r.Method == http.MethodGet && path == "/images/side:latest/json":
			return jsonResponse(200, `{"Id":"sha256:new-side","Config":{}}`), nil
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/images/sha256:"):
			return jsonResponse(200, `{"Id":"`+strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")+`","Config":{}}`), nil
		case r.Method == http.MethodPost && path == "/containers/side-old/stop":
			sideStops++
			if sideStops > 1 {
				// Removed after its first recreation, as the daemon would report.
				return jsonResponse(404, `{"message":"No such container: side-old"}`), nil
			}
			return jsonResponse(204, ""), nil
		case r.Method == http.MethodPost && path == "/containers/app-old/stop",
			r.Method == http.MethodPost && strings.HasSuffix(path, "/rename"),
			r.Method == http.MethodPost && strings.HasSuffix(path, "/start"),
			r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
			return jsonResponse(204, ""), nil
		case r.Method == http.MethodPost && path == "/containers/create":
			name := strings.TrimPrefix(r.URL.Query().Get("name"), "/")
			if name == "side" {
				sideCreates++
			}
			return jsonResponse(201, `{"Id":"`+name+`-new"}`), nil
		case r.Method == http.MethodGet && path == "/containers/json":
			return jsonResponse(200, `[{"Id":"side-old","Names":["/side"],"HostConfig":{"NetworkMode":"container:app-old"}},{"Id":"app-new","Names":["/app"],"HostConfig":{"NetworkMode":"bridge"}}]`), nil
		case r.Method == http.MethodGet && path == "/containers/side-old/json":
			return jsonResponse(200, sideInspect), nil
		case r.Method == http.MethodGet && path == "/containers/app-new/json":
			return jsonResponse(200, `{"Id":"app-new","Name":"/app","HostConfig":{"NetworkMode":"bridge"}}`), nil
		}
		return nil, fmt.Errorf("unexpected request %s %s", r.Method, path)
	})
	cli, err := engine.New("http://docker.invalid", transport)
	if err != nil {
		t.Fatal(err)
	}

	groups := map[string][]engine.Container{
		"a:app":  {inspected(t, appInspect)},
		"b:side": {inspected(t, sideInspect)},
	}
	if err := UpdateGroups(context.Background(), cli, groups, false, false, nil); err != nil {
		t.Fatalf("UpdateGroups() error = %v\n%s", err, logs.String())
	}
	if sideStops != 1 || sideCreates != 1 {
		t.Errorf("side stopped %d times and created %d times, want once each\n%s", sideStops, sideCreates, logs.String())
	}
	if !strings.Contains(logs.String(), "already recreated") {
		t.Errorf("no skip message for the dependent's own group\n%s", logs.String())
	}
}

// A network dependent whose recreation fails is left stopped: its rollback
// cannot restart it, and the next cycle only lists running containers. The
// group must report the failure instead of succeeding.
func TestUpdateGroupsReportsFailedNetworkDependent(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	const appInspect = `{"Id":"app-old","Name":"/app","Image":"sha256:old",
		"Config":{"Image":"app:latest"},"HostConfig":{"NetworkMode":"bridge"}}`
	const sideInspect = `{"Id":"side-old","Name":"/side","Image":"sha256:side",
		"Config":{"Image":"side:1"},"HostConfig":{"NetworkMode":"container:app-old"}}`

	transport := fakeTransport(func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/v"+engine.PreferredAPIVersion)
		switch {
		case r.Method == http.MethodPost && path == "/images/create":
			return jsonResponse(200, `{"status":"ok"}`), nil
		case r.Method == http.MethodGet && path == "/images/app:latest/json":
			return jsonResponse(200, `{"Id":"sha256:new","Config":{}}`), nil
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/images/sha256:"):
			return jsonResponse(200, `{"Id":"sha256:x","Config":{}}`), nil
		case r.Method == http.MethodPost && path == "/containers/create":
			if strings.TrimPrefix(r.URL.Query().Get("name"), "/") == "side" {
				return jsonResponse(500, `{"message":"boom"}`), nil
			}
			return jsonResponse(201, `{"Id":"app-new"}`), nil
		case r.Method == http.MethodPost && (strings.HasSuffix(path, "/stop") || strings.HasSuffix(path, "/rename") || strings.HasSuffix(path, "/start")),
			r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
			return jsonResponse(204, ""), nil
		case r.Method == http.MethodGet && path == "/containers/json":
			return jsonResponse(200, `[{"Id":"side-old","Names":["/side"],"HostConfig":{"NetworkMode":"container:app-old"}}]`), nil
		case r.Method == http.MethodGet && path == "/containers/side-old/json":
			return jsonResponse(200, sideInspect), nil
		}
		return nil, fmt.Errorf("unexpected request %s %s", r.Method, path)
	})
	cli, err := engine.New("http://docker.invalid", transport)
	if err != nil {
		t.Fatal(err)
	}

	err = UpdateGroups(context.Background(), cli, map[string][]engine.Container{"a:app": {inspected(t, appInspect)}}, false, false, nil)
	if err == nil || !strings.Contains(err.Error(), "side") {
		t.Fatalf("UpdateGroups() error = %v, want the failed dependent named\n%s", err, logs.String())
	}
}

// A failure that repeats every cycle is remembered so it is notified once;
// a successful run of the group forgets it.
func TestUpdateGroupsRemembersLastFailure(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr); clear(lastFailure) })

	pullFails := true
	transport := fakeTransport(func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/v"+engine.PreferredAPIVersion)
		switch {
		case path == "/images/create" && pullFails:
			return jsonResponse(500, `{"message":"registry down"}`), nil
		case path == "/images/create":
			return jsonResponse(200, `{"status":"ok"}`), nil
		case path == "/images/app:latest/json":
			return jsonResponse(200, `{"Id":"sha256:cur","Config":{}}`), nil
		}
		return nil, fmt.Errorf("unexpected request %s %s", r.Method, path)
	})
	cli, err := engine.New("http://docker.invalid", transport)
	if err != nil {
		t.Fatal(err)
	}
	groups := map[string][]engine.Container{"p:app": {inspected(t, `{"Id":"a","Name":"/app","Image":"sha256:cur","Config":{"Image":"app:latest"}}`)}}

	UpdateGroups(context.Background(), cli, groups, false, false, nil)
	if !strings.Contains(lastFailure["p:app"], "registry down") {
		t.Fatalf("lastFailure = %q, want the pull error", lastFailure["p:app"])
	}
	pullFails = false
	if err := UpdateGroups(context.Background(), cli, groups, false, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := lastFailure["p:app"]; ok {
		t.Error("lastFailure kept after a successful run")
	}
}

// A digest-pinned image can never change: no pull is sent, and the warning is
// logged once, not every cycle.
func TestUpdateGroupsSkipsDigestPinnedImages(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr); clear(warnedPinned) })

	transport := fakeTransport(func(r *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	})
	cli, err := engine.New("http://docker.invalid", transport)
	if err != nil {
		t.Fatal(err)
	}
	groups := map[string][]engine.Container{"p:app": {inspected(t, `{"Id":"a","Name":"/app","Image":"sha256:cur","Config":{"Image":"app@sha256:abc"}}`)}}

	for range 2 {
		if err := UpdateGroups(context.Background(), cli, groups, false, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(logs.String(), "pinned by digest"); n != 1 {
		t.Errorf("warning logged %d times, want once\n%s", n, logs.String())
	}
}

// A shutdown that cancels a pull is not remembered (or notified) as a failure.
func TestUpdateGroupsShutdownIsNotAFailure(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr); clear(lastFailure) })

	ctx, cancel := context.WithCancel(context.Background())
	transport := fakeTransport(func(r *http.Request) (*http.Response, error) {
		cancel() // shutdown signal arrives during the pull
		return nil, context.Canceled
	})
	cli, err := engine.New("http://docker.invalid", transport)
	if err != nil {
		t.Fatal(err)
	}
	groups := map[string][]engine.Container{"p:app": {inspected(t, `{"Id":"a","Name":"/app","Image":"sha256:cur","Config":{"Image":"app:latest"}}`)}}

	UpdateGroups(ctx, cli, groups, false, false, nil)
	if _, ok := lastFailure["p:app"]; ok {
		t.Errorf("shutdown recorded as failure: %q", lastFailure["p:app"])
	}
}

// A group key is built from compose labels, which an image can set to join
// another service's group. Each image in a group is pulled and compared on
// its own: neither is recreated against the other's image, and neither
// blocks the other's updates.
func TestUpdateGroupsSplitsGroupByImage(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	var pulled []string
	cli, err := engine.New("http://docker.invalid", fakeTransport(func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/v"+engine.PreferredAPIVersion)
		switch {
		case r.Method == http.MethodPost && path == "/images/create":
			pulled = append(pulled, r.URL.Query().Get("fromImage"))
			return jsonResponse(200, `{"status":"ok"}`), nil
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/json"):
			ref := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")
			return jsonResponse(200, `{"Id":"sha256:`+strings.TrimSuffix(ref, ":latest")+`"}`), nil
		}
		// Any stop/create means a container was compared against the wrong image.
		t.Errorf("unexpected request %s %s", r.Method, path)
		return jsonResponse(404, `{"message":"no"}`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	groups := map[string][]engine.Container{"p:web": {
		{ID: "1", Image: "sha256:web", Config: engine.ContainerConfig{Image: "web:latest"}},
		{ID: "2", Image: "sha256:evil", Config: engine.ContainerConfig{Image: "evil:latest"}},
	}}
	if err := UpdateGroups(context.Background(), cli, groups, false, false, nil); err != nil {
		t.Fatalf("UpdateGroups() error = %v\n%s", err, logs.String())
	}
	if want := []string{"evil", "web"}; !slices.Equal(pulled, want) {
		t.Errorf("pulled = %v, want %v", pulled, want)
	}
}
