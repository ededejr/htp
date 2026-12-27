package fly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const machines = "/v1/apps/htp-probes/machines"

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := New("htp-probes", "registry.fly.io/htp-probes:1", "FlyV1 test-secret")
	if err != nil {
		t.Fatal(err)
	}
	if client.machinesURL != "https://api.machines.dev"+machines {
		t.Fatal("unexpected Machines endpoint")
	}
	client.machinesURL = server.URL + machines
	return client
}

func TestRun(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exitCode int
		stdout   string
	}{
		{"success", 0, "{\"status\":200}\n{\"status\":204}\n"},
		{"failed measurement", 2, "{\"status\":200}\n{\"status\":503}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := []string{"/htp", "https://edede.com/?a=1&b=2", "--count", "2", "--json"}
			var calls []string
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer FlyV1 test-secret" {
					t.Error("missing Fly authorization")
				}
				calls = append(calls, r.Method+" "+r.URL.Path)
				switch r.URL.Path {
				case machines:
					var create struct {
						Region string
						Config struct {
							Image       string
							AutoDestroy bool `json:"auto_destroy"`
							Restart     struct{ Policy string }
							Services    []any
							Init        struct{ Exec []string }
						}
					}
					if err := json.NewDecoder(r.Body).Decode(&create); err != nil {
						t.Error(err)
					}
					cfg := create.Config
					if create.Region != "yyz" || cfg.Image != "registry.fly.io/htp-probes:1" ||
						!cfg.AutoDestroy || cfg.Restart.Policy != "no" || len(cfg.Services) != 0 ||
						!reflect.DeepEqual(cfg.Init.Exec, []string{"/bin/sleep", "240"}) {
						t.Errorf("unexpected Machine request: %+v", create)
					}
					fmt.Fprint(w, `{"id":"abc","region":"yyz","state":"starting"}`)
				case machines + "/abc/wait":
					if r.URL.Query().Get("state") != "started" {
						t.Error("missing started state")
					}
					fmt.Fprint(w, `{"ok":true,"state":"started"}`)
				case machines + "/abc/exec":
					var exec struct {
						Command []string
						Cmd     string
						Timeout int
					}
					if err := json.NewDecoder(r.Body).Decode(&exec); err != nil {
						t.Error(err)
					}
					if !reflect.DeepEqual(exec.Command, cmd) || exec.Cmd != "" || exec.Timeout != 180 {
						t.Errorf("unexpected exec request: %+v", exec)
					}
					fmt.Fprintf(w, `{"stdout":%q,"exit_code":%d,"exit_signal":0}`, tc.stdout, tc.exitCode)
				case machines + "/abc":
					if r.URL.Query().Get("force") != "true" {
						t.Error("must force deletion of a running Machine")
					}
					fmt.Fprint(w, `{"ok":true}`)
				default:
					http.NotFound(w, r)
				}
			})

			out, err := client.Run(context.Background(), "yyz", cmd)
			if err != nil || string(out) != tc.stdout {
				t.Fatalf("got %q, %v", out, err)
			}
			want := []string{"POST " + machines, "GET " + machines + "/abc/wait", "POST " + machines + "/abc/exec", "DELETE " + machines + "/abc"}
			if !reflect.DeepEqual(calls, want) {
				t.Errorf("unexpected Machine lifecycle: %v", calls)
			}
		})
	}
}

func TestRunCleanup(t *testing.T) {
	for _, tc := range []struct {
		name      string
		region    string
		exec      string
		wantError string
	}{
		{"wrong placement", "iad", "", "iad"},
		{"cancel during startup", "yyz", "", "context canceled"},
		{"exit failure", "yyz", `{"exit_code":1,"stdout":"{}","stderr":"test-secret"}`, "code 1"},
		{"no measurements", "yyz", `{"exit_code":2,"stdout":"\n"}`, "code 2"},
		{"terminated", "yyz", `{"exit_signal":9,"exit_code":0}`, "signal 9"},
		{"missing exit status", "yyz", `{"stdout":"{}"}`, "exit code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case machines:
					fmt.Fprintf(w, `{"id":"def","region":%q}`, tc.region)
				case machines + "/def/wait":
					if tc.exec == "" {
						cancel()
						return
					}
					fmt.Fprint(w, `{"ok":true,"state":"started"}`)
				case machines + "/def/exec":
					if tc.exec == "" {
						t.Error("unexpected probe execution")
					}
					fmt.Fprint(w, tc.exec)
				case machines + "/def":
					if r.Method != http.MethodDelete {
						t.Errorf("unexpected cleanup method %q", r.Method)
					}
					http.Error(w, "test-secret", http.StatusConflict)
				default:
					http.NotFound(w, r)
				}
			})

			_, err := client.Run(ctx, "yyz", []string{"/htp", "https://edede.com/", "--count", "1", "--json"})
			if err == nil || !strings.Contains(err.Error(), tc.wantError) ||
				!strings.Contains(err.Error(), "def") || !strings.Contains(err.Error(), "409") ||
				strings.Contains(err.Error(), "test-secret") {
				t.Fatalf("expected safe probe and cleanup errors, got %v", err)
			}
			if ctx.Err() != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("lost cancellation: %v", err)
			}
		})
	}
}
