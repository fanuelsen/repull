package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/fanuelsen/repull/internal/engine"
)

// fakeTransport serves canned Docker API responses without a daemon. Like
// http.Transport, it refuses a request whose context is already done.
type fakeTransport func(*http.Request) (*http.Response, error)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	return f(r)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func assertFilters(t *testing.T, r *http.Request, want map[string][]string) {
	t.Helper()
	var got map[string][]string
	if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &got); err != nil {
		t.Errorf("decode filters %q: %v", r.URL.Query().Get("filters"), err)
		return
	}
	for k, v := range want {
		if !reflect.DeepEqual(got[k], v) {
			t.Errorf("filters[%q] = %v, want %v", k, got[k], v)
		}
	}
}

func TestListRunningContainersSkipsInspectFailures(t *testing.T) {
	rt := fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			assertFilters(t, r, map[string][]string{"status": {"running"}})
			return jsonResponse(200, `[{"Id":"a"},{"Id":"b"}]`), nil
		case strings.HasSuffix(r.URL.Path, "/containers/a/json"):
			return jsonResponse(200, `{"Id":"a","Name":"/a"}`), nil
		case strings.HasSuffix(r.URL.Path, "/containers/b/json"):
			return jsonResponse(500, `{"message":"boom"}`), nil
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		return jsonResponse(404, `{"message":"no"}`), nil
	})
	cli, err := engine.New("http://docker.invalid", rt)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ListRunningContainers(context.Background(), cli)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("got %+v, want exactly container a", got)
	}
}

func TestCleanupSelfUpdateLeftoversSkipsSelfAndNonLeftovers(t *testing.T) {
	leftoverID := "abcdef123456" + strings.Repeat("0", 52)
	otherID := strings.Repeat("f", 64)
	var deleted []string
	deletedImage := false
	rt := fakeTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			assertFilters(t, r, map[string][]string{"label": {"io.repull.app=true"}})
			if r.URL.Query().Get("all") != "1" {
				t.Errorf("all = %q, want 1", r.URL.Query().Get("all"))
			}
			return jsonResponse(200, `[{"Id":"`+leftoverID+`","Names":["/repull-old-abcdef123456"],"ImageID":"sha256:oldrepull"},{"Id":"`+otherID+`","Names":["/repull"]}]`), nil
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/"):
			if r.URL.Query().Get("force") != "1" {
				t.Errorf("force = %q, want 1", r.URL.Query().Get("force"))
			}
			deleted = append(deleted, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			return &http.Response{StatusCode: 204, Body: io.NopCloser(strings.NewReader(""))}, nil
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/images/sha256:oldrepull"):
			deletedImage = true
			return jsonResponse(200, `[]`), nil
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		return jsonResponse(404, `{"message":"no"}`), nil
	})
	cli, err := engine.New("http://docker.invalid", rt)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := CleanupSelfUpdateLeftovers(context.Background(), cli, true)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(deleted, []string{leftoverID}) {
		t.Errorf("deleted = %v, want [%s]", deleted, leftoverID)
	}
	if !reflect.DeepEqual(removed, []string{"repull-old-abcdef123456"}) {
		t.Errorf("removed = %v", removed)
	}
	if !deletedImage {
		t.Error("leftover's image not removed")
	}
}

// TestIsSelfUpdateLeftover verifies that startup cleanup only matches
// containers carrying the exact rename fingerprint self-update produces —
// "<name>-old-<its own short ID>". Anything else (a normal repull instance,
// a container whose image merely bakes in the io.repull.app label, a suffix
// borrowed from a different container's ID) must not match, since matching
// containers are force-removed.
func TestIsSelfUpdateLeftover(t *testing.T) {
	id := "abcdef123456789012345678901234567890"
	short := ShortID(id) // abcdef123456

	tests := []struct {
		name          string
		containerName string
		id            string
		want          bool
	}{
		{name: "renamed leftover", containerName: "repull-old-" + short, id: id, want: true},
		{name: "normal instance name", containerName: "repull", id: id, want: false},
		{name: "suffix from another container's ID", containerName: "repull-old-000000000000", id: id, want: false},
		{name: "suffix only, empty original name", containerName: "-old-" + short, id: id, want: false},
		{name: "empty name", containerName: "", id: id, want: false},
		{name: "old marker without ID", containerName: "repull-old-", id: id, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isSelfUpdateLeftover(tt.containerName, tt.id); got != tt.want {
				t.Errorf("isSelfUpdateLeftover(%q, %q) = %v, want %v", tt.containerName, tt.id, got, tt.want)
			}
		})
	}
}

// TestLooksLikeContainerID verifies the guard that decides whether a
// network_mode ref may be prefix-matched against container IDs. Short hex-like
// names ("db", "cafe") must be treated as names: prefix-matching them against
// IDs could rewire a container into an unrelated network namespace.
func TestLooksLikeContainerID(t *testing.T) {
	tests := []struct {
		ref  string
		want bool
	}{
		{ref: "abcdef123456", want: true}, // short ID
		{ref: "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890", want: true}, // full ID
		{ref: "db", want: false},              // hex-like name, too short
		{ref: "cafe", want: false},            // hex-like name, too short
		{ref: "my-service-name", want: false}, // name with non-hex chars
		{ref: "abcdef12345", want: false},     // 11 chars, below short-ID length
		{ref: "ABCDEF123456", want: false},    // uppercase is not an ID
		{ref: "abcdef12345g", want: false},    // non-hex char
		{ref: "", want: false},
	}

	for _, tt := range tests {
		if got := looksLikeContainerID(tt.ref); got != tt.want {
			t.Errorf("looksLikeContainerID(%q) = %v, want %v", tt.ref, got, tt.want)
		}
	}
}

// TestContainerOnlyLabels verifies that labels inherited unchanged from the
// image are dropped (so the new image's labels apply fresh), while labels the
// user set on the container — including overrides of image labels — are kept.
func TestContainerOnlyLabels(t *testing.T) {
	merged := map[string]string{
		"io.repull.enable":           "true",  // baked into the image
		"com.docker.compose.project": "myapp", // set by compose
		"maintainer":                 "me",    // container overrides image value
	}
	image := map[string]string{
		"io.repull.enable": "true",
		"maintainer":       "upstream",
	}

	got := containerOnlyLabels(merged, image)

	if _, ok := got["io.repull.enable"]; ok {
		t.Errorf("image-inherited label not dropped: %v", got)
	}
	if got["com.docker.compose.project"] != "myapp" {
		t.Errorf("container-set label lost: %v", got)
	}
	if got["maintainer"] != "me" {
		t.Errorf("container override of image label lost: %v", got)
	}

	// Nil/empty image labels: merged map returned unchanged.
	if got := containerOnlyLabels(merged, nil); len(got) != len(merged) {
		t.Errorf("with nil image labels got %v, want all of %v", got, merged)
	}
}

// TestContainerOnlyEnv verifies that env entries inherited unchanged from the
// image are dropped, while container-set entries (new vars, or overrides with
// a different value) are kept.
func TestContainerOnlyEnv(t *testing.T) {
	merged := []string{
		"PATH=/usr/local/bin:/usr/bin", // from the image
		"APP_VERSION=1.2.3",            // from the image
		"DB_HOST=db",                   // set on the container
		"LOG_LEVEL=debug",              // overrides the image's value
	}
	image := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"APP_VERSION=1.2.3",
		"LOG_LEVEL=info",
	}

	got := containerOnlyEnv(merged, image)

	want := []string{"DB_HOST=db", "LOG_LEVEL=debug"}
	if len(got) != len(want) {
		t.Fatalf("containerOnlyEnv = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("containerOnlyEnv[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// Nil/empty image env: merged returned unchanged.
	if got := containerOnlyEnv(merged, nil); len(got) != len(merged) {
		t.Errorf("with nil image env got %v, want all of %v", got, merged)
	}
}

// inspectFixture decodes an inspect JSON document the way
// engine.ContainerInspect does: typed fields plus Raw with json.Number.
func inspectFixture(t *testing.T, js string) engine.Container {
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

func TestApplyPortConfigDropsPortsForContainerNetns(t *testing.T) {
	cfg := map[string]any{"ExposedPorts": map[string]any{"8989/tcp": map[string]any{}}}
	host := map[string]any{
		"NetworkMode":     "container:abc",
		"PublishAllPorts": true,
		"PortBindings":    map[string]any{"8989/tcp": []any{map[string]any{"HostPort": "8989"}}},
	}
	applyPortConfig(cfg, host)
	if _, ok := cfg["ExposedPorts"]; ok {
		t.Errorf("ExposedPorts kept: %v", cfg["ExposedPorts"])
	}
	if _, ok := host["PortBindings"]; ok {
		t.Errorf("PortBindings kept: %v", host["PortBindings"])
	}
	if host["PublishAllPorts"] != false {
		t.Errorf("PublishAllPorts = %v, want false", host["PublishAllPorts"])
	}
}

func TestApplyPortConfigKeepsPortsForBridge(t *testing.T) {
	bindings := map[string]any{"443/tcp": []any{map[string]any{"HostPort": "443"}}}
	cfg := map[string]any{"ExposedPorts": map[string]any{"8080/tcp": map[string]any{}}}
	host := map[string]any{"NetworkMode": "bridge", "PublishAllPorts": true, "PortBindings": bindings}
	applyPortConfig(cfg, host)
	exposed, _ := cfg["ExposedPorts"].(map[string]any)
	for _, p := range []string{"443/tcp", "8080/tcp"} {
		if _, ok := exposed[p]; !ok {
			t.Errorf("ExposedPorts lacks %s: %v", p, exposed)
		}
	}
	if !reflect.DeepEqual(host["PortBindings"], bindings) {
		t.Errorf("PortBindings = %v, want %v", host["PortBindings"], bindings)
	}
	if host["PublishAllPorts"] != true {
		t.Errorf("PublishAllPorts = %v, want true", host["PublishAllPorts"])
	}
}

func TestSanitizeEndpointDropsOldShortIDAlias(t *testing.T) {
	const oldID = "abcdef1234567890"
	ep := engine.Endpoint{
		IPAMConfig: json.RawMessage(`{"IPv4Address":"172.20.0.5"}`),
		Links:      []string{"db:db"},
		Aliases:    []string{"web", ShortID(oldID)},
		DriverOpts: map[string]string{"k": "v"},
		GwPriority: 7,
	}
	got := sanitizeEndpoint(ep, oldID)
	want := ep
	want.Aliases = []string{"web"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sanitizeEndpoint = %+v, want %+v", got, want)
	}
}

// MacAddress is configuration on API 1.44+ (the only place a user-set MAC
// appears in inspect output), so it round-trips; the operational fields do not.
func TestEndpointDecodeDropsRuntimeState(t *testing.T) {
	var ep engine.Endpoint
	in := `{"IPAMConfig":{"IPv4Address":"172.20.0.5"},"Aliases":["web"],"EndpointID":"e","NetworkID":"n","IPAddress":"172.20.0.5","MacAddress":"0a:12:34:56:78:9a"}`
	if err := json.Unmarshal([]byte(in), &ep); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(ep)
	if err != nil {
		t.Fatal(err)
	}
	out := string(b)
	for _, s := range []string{"IPv4Address", `"web"`, `"MacAddress":"0a:12:34:56:78:9a"`} {
		if !strings.Contains(out, s) {
			t.Errorf("encoded endpoint %s lacks %s", out, s)
		}
	}
	for _, s := range []string{"EndpointID", "NetworkID", `"IPAddress"`} {
		if strings.Contains(out, s) {
			t.Errorf("encoded endpoint %s still has %s", out, s)
		}
	}
}

// A MAC address the user configured on an endpoint (macvlan DHCP
// reservations, MAC-based firewall rules) must survive recreation. Inspect
// output cannot tell a configured address from a generated one, so the only
// generated form that is recognizable — 02:42 followed by the endpoint's IPv4
// bytes, as older daemons derive it — is dropped so the replacement gets an
// address matching its own IP; anything else is carried over. A self-update
// runs old and new side by side, so there the address is never carried.
func TestBuildReplacementEndpointMAC(t *testing.T) {
	for _, tc := range []struct {
		name            string
		mac             string
		oldKeepsRunning bool
		want            string
	}{
		{"user-set carried", "0a:12:34:56:78:9a", false, "0a:12:34:56:78:9a"},
		{"random daemon-generated carried", "1e:fd:2f:76:96:49", false, "1e:fd:2f:76:96:49"},
		{"derived from IP dropped", "02:42:0a:5d:00:03", false, ""},
		{"02:42 prefix with other bytes carried", "02:42:0a:5d:00:99", false, "02:42:0a:5d:00:99"},
		{"side by side never carried", "0a:12:34:56:78:9a", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := inspectFixture(t, fmt.Sprintf(`{"Id":"abcdef1234567890","Name":"/web","Image":"sha256:1",
				"Config":{"Image":"web:1"},"HostConfig":{"NetworkMode":"net"},
				"NetworkSettings":{"Networks":{"net":{"MacAddress":%q,"IPAddress":"10.93.0.3","Aliases":["web"]}}}}`, tc.mac))
			cli, err := engine.New("http://docker.invalid", imageOnlyTransport(t, nil))
			if err != nil {
				t.Fatal(err)
			}
			r, err := buildReplacement(context.Background(), cli, old, nil, tc.oldKeepsRunning)
			if err != nil {
				t.Fatal(err)
			}
			nc, _ := r.body["NetworkingConfig"].(map[string]any)
			eps, _ := nc["EndpointsConfig"].(map[string]engine.Endpoint)
			if got := eps["net"].MacAddress; got != tc.want {
				t.Errorf("create body MacAddress = %q, want %q", got, tc.want)
			}
			if got := r.endpoints["net"].MacAddress; got != tc.want {
				t.Errorf("endpoints MacAddress = %q, want %q", got, tc.want)
			}
			if !reflect.DeepEqual(eps["net"].Aliases, []string{"web"}) {
				t.Errorf("Aliases = %v, want [web]", eps["net"].Aliases)
			}
		})
	}
}

// imageOnlyTransport answers image inspects with an image that has no env or
// labels, so containerOnlyEnv/Labels keep the container's values as-is.
func imageOnlyTransport(t *testing.T, extra map[string]string) fakeTransport {
	return func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/v"+engine.PreferredAPIVersion)
		if r.Method == http.MethodGet && strings.HasPrefix(path, "/images/") {
			return jsonResponse(200, `{"Id":"sha256:1","Config":{"Env":[],"Labels":{}}}`), nil
		}
		if body, ok := extra[r.Method+" "+path]; ok {
			return jsonResponse(200, body), nil
		}
		t.Errorf("unexpected request %s %s", r.Method, path)
		return jsonResponse(404, `{"message":"no"}`), nil
	}
}

func TestBuildReplacementPassesUnknownFieldsThrough(t *testing.T) {
	old := inspectFixture(t, `{"Id":"abcdef1234567890","Name":"/web","Image":"sha256:1",
		"Config":{"Image":"web:1","Hostname":"web","MacAddress":"02:42:00","Env":["A=1"],"Labels":{}},
		"HostConfig":{"NetworkMode":"bridge","Memory":9007199254740993,"FutureField":{"x":1},"ContainerIDFile":"/tmp/id","ConsoleSize":[0,0]}}`)
	cli, err := engine.New("http://docker.invalid", imageOnlyTransport(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	r, err := buildReplacement(context.Background(), cli, old, nil, false)
	if err != nil {
		t.Fatal(err)
	}

	host, _ := r.body["HostConfig"].(map[string]any)
	if _, ok := host["FutureField"]; !ok {
		t.Errorf("HostConfig lost FutureField: %v", host)
	}
	if host["Memory"] != json.Number("9007199254740993") {
		t.Errorf("Memory = %#v, want json.Number 9007199254740993", host["Memory"])
	}
	for _, k := range []string{"ContainerIDFile", "ConsoleSize"} {
		if _, ok := host[k]; ok {
			t.Errorf("HostConfig still has %s", k)
		}
	}
	if r.body["Hostname"] != "web" {
		t.Errorf("Hostname = %v, want web", r.body["Hostname"])
	}
	if _, ok := r.body["MacAddress"]; ok {
		t.Error("body still has MacAddress")
	}
	if env, _ := r.body["Env"].([]string); !reflect.DeepEqual(env, []string{"A=1"}) {
		t.Errorf("Env = %#v, want [A=1]", r.body["Env"])
	}
	b, err := json.Marshal(r.body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"Memory":9007199254740993`) {
		t.Errorf("encoded body does not carry Memory exactly: %s", b)
	}

	// The inspect data must be left intact for retries and rollbacks.
	if _, ok := old.Raw["Config"].(map[string]any)["MacAddress"]; !ok {
		t.Error("old.Raw Config was mutated")
	}
	if _, ok := old.Raw["HostConfig"].(map[string]any)["ContainerIDFile"]; !ok {
		t.Error("old.Raw HostConfig was mutated")
	}
}

// A user-set hostname survives recreation in every network mode the daemon
// accepts it in — including host and none, which only reject it in the CLI's
// imagination. Only a container: mode (shares another container's hostname)
// and the daemon's default hostname (the old short ID) are dropped.
func TestBuildReplacementDropsDefaultHostname(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		hostname string
		keep     bool
	}{
		{"bridge", "abcdef123456", false}, // ShortID of the old container: daemon default
		{"bridge", "web", true},           // user-set
		{"host", "web", true},
		{"none", "web", true},
		{"none", "abcdef123456", false},
		{"container:abc", "web", false},
	} {
		old := inspectFixture(t, fmt.Sprintf(`{"Id":"abcdef1234567890","Name":"/web","Image":"sha256:1",
			"Config":{"Image":"web:1","Hostname":%q},"HostConfig":{"NetworkMode":%q}}`, tc.hostname, tc.mode))
		rt := imageOnlyTransport(t, map[string]string{"GET /containers/abc/json": `{"Id":"abc123"}`})
		cli, err := engine.New("http://docker.invalid", rt)
		if err != nil {
			t.Fatal(err)
		}
		r, err := buildReplacement(context.Background(), cli, old, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := r.body["Hostname"]
		if tc.keep && got != tc.hostname {
			t.Errorf("%s hostname %q: got %v, want kept", tc.mode, tc.hostname, got)
		}
		if !tc.keep && ok {
			t.Errorf("%s hostname %q: still in body, want dropped", tc.mode, tc.hostname)
		}
	}
}

func TestBuildReplacementContainerNetns(t *testing.T) {
	old := inspectFixture(t, `{"Id":"abcdef1234567890","Name":"/web","Image":"sha256:1",
		"Config":{"Image":"web:1","Hostname":"web","ExposedPorts":{"80/tcp":{}}},
		"HostConfig":{"NetworkMode":"container:abc","PortBindings":{"80/tcp":[{"HostPort":"80"}]},"PublishAllPorts":true}}`)
	rt := imageOnlyTransport(t, map[string]string{"GET /containers/abc/json": `{"Id":"abc123"}`})
	cli, err := engine.New("http://docker.invalid", rt)
	if err != nil {
		t.Fatal(err)
	}
	r, err := buildReplacement(context.Background(), cli, old, nil, false)
	if err != nil {
		t.Fatal(err)
	}

	for _, k := range []string{"Hostname", "ExposedPorts"} {
		if _, ok := r.body[k]; ok {
			t.Errorf("body still has %s", k)
		}
	}
	host, _ := r.body["HostConfig"].(map[string]any)
	if _, ok := host["PortBindings"]; ok {
		t.Error("HostConfig still has PortBindings")
	}
	if host["PublishAllPorts"] != false {
		t.Errorf("PublishAllPorts = %v, want false", host["PublishAllPorts"])
	}
	if host["NetworkMode"] != "container:abc123" {
		t.Errorf("NetworkMode = %v, want container:abc123", host["NetworkMode"])
	}
}

func TestBuildReplacementNetworks(t *testing.T) {
	old := inspectFixture(t, `{"Id":"abcdef1234567890","Name":"/web","Image":"sha256:1",
		"Config":{"Image":"web:1"},"HostConfig":{"NetworkMode":"bridge"},
		"NetworkSettings":{"Networks":{"b":{"Aliases":["x"]},"a":{"Aliases":["y"]}}}}`)
	cli, err := engine.New("http://docker.invalid", imageOnlyTransport(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	r, err := buildReplacement(context.Background(), cli, old, nil, false)
	if err != nil {
		t.Fatal(err)
	}

	nc, _ := r.body["NetworkingConfig"].(map[string]any)
	eps, _ := nc["EndpointsConfig"].(map[string]engine.Endpoint)
	if len(eps) != 1 || !reflect.DeepEqual(eps["a"].Aliases, []string{"y"}) {
		t.Errorf("EndpointsConfig = %+v, want only a", eps)
	}
	if !reflect.DeepEqual(r.additionalNetworks, []string{"b"}) {
		t.Errorf("additionalNetworks = %v, want [b]", r.additionalNetworks)
	}
	if !reflect.DeepEqual(r.endpoints["b"].Aliases, []string{"x"}) {
		t.Errorf("endpoints[b] = %+v, want aliases [x]", r.endpoints["b"])
	}
}
