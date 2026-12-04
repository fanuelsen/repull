package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// captured is one request seen by the fake transport.
type captured struct {
	Method string
	Path   string
	Query  map[string][]string
	Body   string
}

// fakeClient returns a client whose transport records requests into *got and
// answers with status and body.
func fakeClient(t *testing.T, got *captured, status int, body string) *Client {
	t.Helper()
	c, err := New("http://docker.invalid", rt(func(r *http.Request) (*http.Response, error) {
		*got = captured{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query()}
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			got.Body = string(b)
		}
		return resp(status, body), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestContainerListQuery(t *testing.T) {
	var got captured
	c := fakeClient(t, &got, 200, `[{"Id":"a","Names":["/x"]}]`)
	filters := map[string][]string{"status": {"running"}, "label": {"io.repull.app=true"}}
	list, err := c.ContainerList(context.Background(), true, filters)
	if err != nil {
		t.Fatal(err)
	}
	if got.Method != "GET" || got.Path != apiPrefix+"/containers/json" {
		t.Errorf("request = %s %s", got.Method, got.Path)
	}
	if got.Query["all"][0] != "1" {
		t.Errorf("all = %v", got.Query["all"])
	}
	var decoded map[string][]string
	if err := json.Unmarshal([]byte(got.Query["filters"][0]), &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, filters) {
		t.Errorf("filters = %v", decoded)
	}
	if len(list) != 1 || list[0].ID != "a" || list[0].Names[0] != "/x" {
		t.Errorf("list = %+v", list)
	}

	if _, err := c.ContainerList(context.Background(), false, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Query["all"]; ok {
		t.Errorf("all sent: %v", got.Query)
	}
	if _, ok := got.Query["filters"]; ok {
		t.Errorf("filters sent: %v", got.Query)
	}
}

const inspectBody = `{"Id":"abc","Name":"/web","Image":"sha256:1","Config":{"Image":"web:1","Labels":{"k":"v"},"Env":["A=1"],"Hostname":"web"},` +
	`"HostConfig":{"NetworkMode":"bridge","AutoRemove":true,"Memory":1024},"NetworkSettings":{"Networks":{"n":{"Aliases":["web"],"IPAddress":"10.0.0.2"}}}}`

func TestContainerInspectTypedAndRaw(t *testing.T) {
	var got captured
	c := fakeClient(t, &got, 200, inspectBody)
	ct, err := c.ContainerInspect(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	if got.Method != "GET" || got.Path != apiPrefix+"/containers/abc/json" {
		t.Errorf("request = %s %s", got.Method, got.Path)
	}
	if ct.ID != "abc" || ct.Name != "/web" || ct.Image != "sha256:1" {
		t.Errorf("container = %+v", ct)
	}
	if ct.Config.Image != "web:1" || ct.Config.Labels["k"] != "v" || ct.Config.Env[0] != "A=1" || ct.Config.Hostname != "web" {
		t.Errorf("config = %+v", ct.Config)
	}
	if ct.HostConfig.NetworkMode != "bridge" || !ct.HostConfig.AutoRemove {
		t.Errorf("hostconfig = %+v", ct.HostConfig)
	}
	ep, ok := ct.NetworkSettings.Networks["n"]
	if !ok || len(ep.Aliases) != 1 || ep.Aliases[0] != "web" {
		t.Errorf("networks = %+v", ct.NetworkSettings.Networks)
	}
	if ct.Raw["Id"] != "abc" {
		t.Errorf("Raw[Id] = %v", ct.Raw["Id"])
	}
	hc, _ := ct.Raw["HostConfig"].(map[string]any)
	if hc["Memory"] != json.Number("1024") {
		t.Errorf("Raw Memory = %#v", hc["Memory"])
	}
}

func TestContainerInspectRawRoundTripsLargeIntegers(t *testing.T) {
	var got captured
	c := fakeClient(t, &got, 200, `{"Id":"abc","HostConfig":{"Memory":9007199254740993}}`)
	ct, err := c.ContainerInspect(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(ct.Raw["HostConfig"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "9007199254740993") {
		t.Errorf("marshaled = %s", b)
	}
}

func TestContainerCreateRequest(t *testing.T) {
	var got captured
	c := fakeClient(t, &got, 201, `{"Id":"new","Warnings":["w"]}`)
	body := map[string]any{"Image": "web:1", "HostConfig": map[string]any{"AutoRemove": true}}
	id, err := c.ContainerCreate(context.Background(), "web", body)
	if err != nil {
		t.Fatal(err)
	}
	if id != "new" {
		t.Errorf("id = %q", id)
	}
	if got.Method != "POST" || got.Path != apiPrefix+"/containers/create" || got.Query["name"][0] != "web" {
		t.Errorf("request = %s %s %v", got.Method, got.Path, got.Query)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(got.Body), &sent); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sent, body) {
		t.Errorf("body = %s", got.Body)
	}
}

func TestContainerStopTimeout(t *testing.T) {
	var got captured
	c := fakeClient(t, &got, 204, "")
	for _, tc := range []struct {
		timeout int
		want    string // "" = absent
	}{{-1, ""}, {0, "0"}, {10, "10"}} {
		if err := c.ContainerStop(context.Background(), "abc", tc.timeout); err != nil {
			t.Fatal(err)
		}
		if got.Method != "POST" || got.Path != apiPrefix+"/containers/abc/stop" {
			t.Errorf("request = %s %s", got.Method, got.Path)
		}
		v, ok := got.Query["t"]
		if tc.want == "" && ok {
			t.Errorf("timeout %d: t sent = %v", tc.timeout, v)
		}
		if tc.want != "" && (!ok || v[0] != tc.want) {
			t.Errorf("timeout %d: t = %v", tc.timeout, v)
		}
	}
}

func TestContainerRemoveForce(t *testing.T) {
	var got captured
	c := fakeClient(t, &got, 204, "")
	if err := c.ContainerRemove(context.Background(), "abc", false); err != nil {
		t.Fatal(err)
	}
	if got.Method != "DELETE" || got.Path != apiPrefix+"/containers/abc" {
		t.Errorf("request = %s %s", got.Method, got.Path)
	}
	if _, ok := got.Query["force"]; ok {
		t.Errorf("force sent: %v", got.Query)
	}
	if err := c.ContainerRemove(context.Background(), "abc", true); err != nil {
		t.Fatal(err)
	}
	if got.Query["force"][0] != "1" {
		t.Errorf("force = %v", got.Query["force"])
	}
}

func TestContainerRenameWaitStartConnect(t *testing.T) {
	var got captured
	c := fakeClient(t, &got, 204, "")
	ctx := context.Background()

	if err := c.ContainerRename(ctx, "abc", "new"); err != nil {
		t.Fatal(err)
	}
	if got.Method != "POST" || got.Path != apiPrefix+"/containers/abc/rename" || got.Query["name"][0] != "new" {
		t.Errorf("rename = %+v", got)
	}

	if err := c.ContainerStart(ctx, "abc"); err != nil {
		t.Fatal(err)
	}
	if got.Method != "POST" || got.Path != apiPrefix+"/containers/abc/start" {
		t.Errorf("start = %+v", got)
	}

	if err := c.NetworkConnect(ctx, "net", "abc", Endpoint{Aliases: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	if got.Method != "POST" || got.Path != apiPrefix+"/networks/net/connect" {
		t.Errorf("connect = %+v", got)
	}
	if got.Body != `{"Container":"abc","EndpointConfig":{"Aliases":["a"]}}` {
		t.Errorf("connect body = %s", got.Body)
	}

	cw := fakeClient(t, &got, 200, `{"StatusCode":137}`)
	wr, err := cw.ContainerWait(ctx, "abc", WaitConditionRemoved)
	if err != nil {
		t.Fatal(err)
	}
	if got.Method != "POST" || got.Path != apiPrefix+"/containers/abc/wait" || got.Query["condition"][0] != "removed" {
		t.Errorf("wait = %+v", got)
	}
	if wr.StatusCode != 137 || wr.Error != nil {
		t.Errorf("wait response = %+v", wr)
	}
}

func TestContainerEndpointsPropagateError(t *testing.T) {
	var got captured
	c := fakeClient(t, &got, 500, `{"message":"boom"}`)
	ctx := context.Background()
	calls := map[string]func() error{
		"list":    func() error { _, err := c.ContainerList(ctx, true, nil); return err },
		"inspect": func() error { _, err := c.ContainerInspect(ctx, "a"); return err },
		"create":  func() error { _, err := c.ContainerCreate(ctx, "n", map[string]any{}); return err },
		"start":   func() error { return c.ContainerStart(ctx, "a") },
		"stop":    func() error { return c.ContainerStop(ctx, "a", DefaultStopTimeout) },
		"rename":  func() error { return c.ContainerRename(ctx, "a", "b") },
		"remove":  func() error { return c.ContainerRemove(ctx, "a", true) },
		"wait":    func() error { _, err := c.ContainerWait(ctx, "a", WaitConditionRemoved); return err },
		"connect": func() error { return c.NetworkConnect(ctx, "n", "a", Endpoint{}) },
	}
	for name, call := range calls {
		err := call()
		var e *Error
		if !errors.As(err, &e) || e.Status != 500 || e.Message != "boom" {
			t.Errorf("%s: err = %#v", name, err)
		}
	}
}
