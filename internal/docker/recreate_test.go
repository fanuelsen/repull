package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/fanuelsen/repull/internal/engine"
)

// Exercise the real engine request flow without a Docker daemon. In particular,
// stopping an AutoRemove container must never be followed by renaming or
// restarting the old ID, and creating its replacement must wait for removal.
//
// Cancelling ctx once the stop has been requested must not abandon the
// sequence: the daemon finishes a stop whose request was aborted, so an
// update that bails out there would leave the old container stopped under
// its original name, with no replacement and — being stopped through the
// API — no restart on reboot. The cases with cancelDuring set cancel the
// caller's context from inside the stop or wait request and expect the
// update to complete anyway, with no request seeing the cancellation.
func TestRecreateContainer(t *testing.T) {
	for _, tt := range []struct {
		name          string
		autoRemove    bool
		removedOnStop bool
		stopStatus    int
		waitStatus    int
		waitError     bool
		cancelDuring  string
		createFails   bool
		startFails    bool
		rollbackFails bool
		wantError     string
		wantRollback  bool
	}{
		{name: "auto-remove already removed", autoRemove: true, removedOnStop: true},
		{name: "auto-remove waits for removal", autoRemove: true},
		{name: "auto-remove missing at stop", autoRemove: true, stopStatus: 404},
		{name: "auto-remove stop failure", autoRemove: true, stopStatus: 500, wantError: "failed to stop"},
		{name: "auto-remove wait HTTP failure", autoRemove: true, waitStatus: 500, wantError: "failed to wait"},
		{name: "auto-remove wait response failure", autoRemove: true, waitError: true, wantError: "removal failed"},
		{name: "auto-remove canceled during wait completes", autoRemove: true, cancelDuring: "wait"},
		{name: "auto-remove creation failure", autoRemove: true, createFails: true, wantError: "rollback unavailable"},
		{name: "auto-remove start failure", autoRemove: true, startFails: true, wantError: "rollback unavailable"},
		{name: "normal update"},
		{name: "normal canceled during stop completes", cancelDuring: "stop"},
		{name: "normal stop failure restarts old", stopStatus: 500, wantError: "failed to stop", wantRollback: true},
		{name: "normal creation failure rolls back", createFails: true, wantError: "failed to create", wantRollback: true},
		{name: "normal start failure rolls back", startFails: true, wantError: "failed to start", wantRollback: true},
		{name: "normal failed rollback is reported", createFails: true, rollbackFails: true, wantError: "rollback failed", wantRollback: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			const oldID = "abcdef1234567890"
			const newID = "replacement"
			old := engine.Container{
				ID: oldID, Name: "/app", Image: "sha256:old",
				HostConfig: engine.HostConfig{AutoRemove: tt.autoRemove, NetworkMode: "bridge"},
				Config:     engine.ContainerConfig{Image: "app:latest", Env: []string{"APP_SETTING=custom"}},
			}
			// Raw carries the same data, so the create body is built through
			// the real pass-through path.
			old.Raw = inspectFixture(t, fmt.Sprintf(`{"Id":%q,"Name":"/app","Image":"sha256:old",
				"HostConfig":{"AutoRemove":%t,"NetworkMode":"bridge"},
				"Config":{"Image":"app:latest","Env":["APP_SETTING=custom"]}}`, oldID, tt.autoRemove)).Raw
			inspected, stopped, removed, renamed := false, false, false, false
			created, newRunning, rolledBack, newRemoved := false, false, false, false
			transport := fakeTransport(func(r *http.Request) (*http.Response, error) {
				path := strings.TrimPrefix(r.URL.Path, "/v"+engine.PreferredAPIVersion)
				switch {
				case r.Method == "GET" && strings.HasPrefix(path, "/images/"):
					if stopped {
						t.Error("replacement config read after stop; the old container may already be removed")
					}
					inspected = true
					return jsonResponse(200, `{"Id":"sha256:old","Config":{}}`), nil
				case r.Method == "POST" && path == "/containers/"+oldID+"/stop":
					if !inspected {
						t.Error("stop requested before preparing replacement config")
					}
					if r.URL.Query().Has("t") {
						t.Error("stop must retain the container's own stop timeout")
					}
					if tt.stopStatus == 500 {
						return jsonResponse(500, `{"message":"stop failed"}`), nil
					}
					if tt.cancelDuring == "stop" {
						cancel()
						if r.Context().Err() != nil {
							t.Error("stop request shares the caller's cancellation")
						}
					}
					stopped = true
					removed = tt.removedOnStop || tt.stopStatus == 404
					if tt.stopStatus == 404 {
						return jsonResponse(404, `{"message":"No such container"}`), nil
					}
					return jsonResponse(204, ""), nil
				case r.Method == "POST" && path == "/containers/"+oldID+"/wait":
					if !tt.autoRemove || !stopped || r.URL.Query().Get("condition") != "removed" {
						t.Error("must wait for removal after stopping an AutoRemove container")
					}
					if tt.cancelDuring == "wait" {
						cancel()
						if r.Context().Err() != nil {
							t.Error("wait request shares the caller's cancellation")
						}
					}
					if tt.waitStatus == 500 {
						return jsonResponse(500, `{"message":"wait failed"}`), nil
					}
					if tt.waitError {
						return jsonResponse(200, `{"StatusCode":0,"Error":{"Message":"removal failed"}}`), nil
					}
					if removed {
						return jsonResponse(404, `{"message":"No such container"}`), nil
					}
					removed = true
					// Non-zero exit is expected when stopping some applications;
					// only the wait error, not the exit code, prevents recreation.
					return jsonResponse(200, `{"StatusCode":137}`), nil
				case r.Method == "POST" && path == "/containers/"+oldID+"/rename":
					if tt.autoRemove {
						t.Error("must not rename an AutoRemove container after stop")
						return jsonResponse(404, `{"message":"No such container"}`), nil
					}
					renamed = r.URL.Query().Get("name") != old.Name
					return jsonResponse(204, ""), nil
				case r.Method == "POST" && path == "/containers/create":
					created = true
					if !stopped || (tt.autoRemove && !removed) || (!tt.autoRemove && !renamed) {
						t.Error("replacement created before the old container released its name")
					}
					var config struct {
						Image      string
						Env        []string
						HostConfig struct{ AutoRemove bool }
					}
					if err := json.NewDecoder(r.Body).Decode(&config); err != nil {
						t.Fatal(err)
					}
					if config.HostConfig.AutoRemove != tt.autoRemove || config.Image != "app:latest" || r.URL.Query().Get("name") != old.Name {
						t.Error("replacement did not preserve AutoRemove, image reference, and name")
					}
					if len(config.Env) != 1 || config.Env[0] != "APP_SETTING=custom" {
						t.Errorf("replacement lost environment: %v", config.Env)
					}
					if tt.createFails {
						return jsonResponse(500, `{"message":"create failed"}`), nil
					}
					return jsonResponse(201, `{"Id":"replacement"}`), nil
				case r.Method == "POST" && path == "/containers/"+newID+"/start":
					if tt.startFails {
						return jsonResponse(500, `{"message":"start failed"}`), nil
					}
					newRunning = true
					return jsonResponse(204, ""), nil
				case r.Method == "POST" && path == "/containers/"+oldID+"/start":
					if removed || tt.autoRemove || renamed {
						t.Error("rollback attempted on a removed or still-renamed container")
					}
					rolledBack = true
					if tt.rollbackFails {
						return jsonResponse(500, `{"message":"cannot join network namespace"}`), nil
					}
					return jsonResponse(204, ""), nil
				case r.Method == "DELETE" && path == "/containers/"+newID:
					newRemoved = true
					return jsonResponse(204, ""), nil
				case r.Method == "DELETE" && path == "/containers/"+oldID:
					if tt.autoRemove || !newRunning {
						t.Error("old container removed unnecessarily or before replacement started")
					}
					removed = true
					return jsonResponse(204, ""), nil
				default:
					return nil, fmt.Errorf("unexpected request: %s %s", r.Method, path)
				}
			})
			cli, err := engine.New("http://docker.invalid", transport)
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			id, err := RecreateContainer(ctx, cli, old, nil)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("error = %v, want %q", err, tt.wantError)
				}
				if !tt.createFails && !tt.startFails && created {
					t.Error("created replacement despite stop/wait failure")
				}
			} else if err != nil || id != newID || !newRunning || !removed {
				t.Fatalf("update failed: id=%q err=%v running=%v removed=%v", id, err, newRunning, removed)
			}
			if rolledBack != tt.wantRollback {
				t.Errorf("rollback = %v, want %v", rolledBack, tt.wantRollback)
			}
			if tt.startFails && !newRemoved {
				t.Error("failed replacement was not cleaned up")
			}
		})
	}
}

// Self-update creates the replacement while the old container is still
// running on the same networks, so its MAC address must not be reused.
func TestCreateAndStartContainerDropsMAC(t *testing.T) {
	old := inspectFixture(t, `{"Id":"abcdef1234567890","Name":"/repull","Image":"sha256:1",
		"Config":{"Image":"repull:1"},"HostConfig":{"NetworkMode":"net"},
		"NetworkSettings":{"Networks":{"net":{"MacAddress":"0a:12:34:56:78:9a","IPAddress":"10.93.0.3"}}}}`)
	created, started := false, false
	rt := fakeTransport(func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/v"+engine.PreferredAPIVersion)
		switch {
		case r.Method == "GET" && strings.HasPrefix(path, "/images/"):
			return jsonResponse(200, `{"Id":"sha256:1","Config":{}}`), nil
		case r.Method == "POST" && path == "/containers/create":
			created = true
			var body struct {
				NetworkingConfig struct {
					EndpointsConfig map[string]map[string]any
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if mac, ok := body.NetworkingConfig.EndpointsConfig["net"]["MacAddress"]; ok {
				t.Errorf("self-update replacement sent MacAddress %v", mac)
			}
			return jsonResponse(201, `{"Id":"new"}`), nil
		case r.Method == "POST" && path == "/containers/new/start":
			started = true
			return jsonResponse(204, ""), nil
		default:
			return nil, fmt.Errorf("unexpected request: %s %s", r.Method, path)
		}
	})
	cli, err := engine.New("http://docker.invalid", rt)
	if err != nil {
		t.Fatal(err)
	}
	if err := CreateAndStartContainer(context.Background(), cli, old, "repull-new"); err != nil {
		t.Fatal(err)
	}
	if !created || !started {
		t.Errorf("created=%v started=%v, want both", created, started)
	}
}

// A Container without inspect data must be refused before any daemon call:
// a replacement built from the typed fields alone would lose mounts, ports
// and restart policy, yet start fine and get the old container removed.
func TestRecreateContainerRefusesNilRaw(t *testing.T) {
	old := engine.Container{
		ID: "abcdef1234567890", Name: "/app", Image: "sha256:old",
		HostConfig: engine.HostConfig{NetworkMode: "bridge"},
		Config:     engine.ContainerConfig{Image: "app:latest"},
	}
	for _, tt := range []struct {
		name string
		call func(context.Context, *engine.Client) error
	}{
		{"RecreateContainer", func(ctx context.Context, cli *engine.Client) error {
			_, err := RecreateContainer(ctx, cli, old, nil)
			return err
		}},
		{"CreateAndStartContainer", func(ctx context.Context, cli *engine.Client) error {
			return CreateAndStartContainer(ctx, cli, old, "app-new")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requests := 0
			rt := fakeTransport(func(r *http.Request) (*http.Response, error) {
				requests++
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			})
			cli, err := engine.New("http://docker.invalid", rt)
			if err != nil {
				t.Fatal(err)
			}
			err = tt.call(context.Background(), cli)
			if err == nil || !strings.Contains(err.Error(), "no inspect data") {
				t.Fatalf("error = %v, want %q", err, "no inspect data")
			}
			if requests != 0 {
				t.Errorf("%d requests made, want none", requests)
			}
		})
	}
}
