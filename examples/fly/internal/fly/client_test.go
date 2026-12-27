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
	"time"

	"github.com/ededejr/htp/examples/fly/internal/probe"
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
	client.logsURL = server.URL + "/api/v1/apps/htp-probes/logs"
	return client
}

var testPlan = probe.Plan{
	Target: "https://example.invalid/?a=1&b=2", Count: 2, Protocol: "auto", Timeout: 5 * time.Second,
}

func TestOneShotRun(t *testing.T) {
	var calls []string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/apps/htp-probes/logs" {
			calls = append(calls, "logs")
			fmt.Fprint(w, fixturePage("",
				fixtureRecord("one", "abc", "yyz", "app", earlyLine),
				fixtureRecord("two", "abc", "yyz", "app", lateLine)))
			return
		}
		if r.Header.Get("Authorization") != "Bearer FlyV1 test-secret" {
			t.Error("missing Machines authorization")
		}
		endpoint := r.Method + " " + strings.TrimPrefix(r.URL.Path, machines)
		calls = append(calls, endpoint)
		switch endpoint {
		case "POST ":
			var create struct {
				Region     string
				SkipLaunch bool `json:"skip_launch"`
				Config     struct {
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
			if create.Region != "yyz" || !create.SkipLaunch || cfg.Image != "registry.fly.io/htp-probes:1" ||
				!cfg.AutoDestroy || cfg.Restart.Policy != "no" || len(cfg.Services) != 0 ||
				!reflect.DeepEqual(cfg.Init.Exec, testPlan.Command()) {
				t.Errorf("unexpected Machine request: %+v", create)
			}
			fmt.Fprint(w, `{"id":"abc","region":"yyz","created_at":"2026-01-01T00:00:00Z"}`)
		case "GET /abc/wait":
			state := r.URL.Query().Get("state")
			calls[len(calls)-1] += " " + state
			if len(calls) == 4 { // Simulate a probe that outlasts a long poll.
				w.WriteHeader(http.StatusRequestTimeout)
				return
			}
			fmt.Fprintf(w, `{"ok":true,"state":%q}`, state)
		case "POST /abc/start":
			fmt.Fprint(w, `{}`)
		case "GET /abc/events":
			fmt.Fprint(w, `[{"type":"destroy"},{"type":"exit","request":{"exit_event":{"exit_code":2,"guest_exit_code":0,"signal":-1,"guest_signal":-1}}}]`)
		default:
			t.Errorf("unexpected request %s", endpoint)
		}
	})
	rows, err := testPlan.Run(t.Context(), client, []string{"yyz"}, 1)
	if err != nil || len(rows) != 1 || rows[0].Error != "" || rows[0].HTTPErrors != 1 || rows[0].Successful != 1 {
		t.Fatalf("expected both measurements, got %+v, %v", rows, err)
	}
	want := []string{"POST ", "GET /abc/wait stopped", "POST /abc/start", "GET /abc/wait destroyed",
		"GET /abc/wait destroyed", "GET /abc/events", "logs"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("unexpected Machine lifecycle: %v", calls)
	}
}

func TestCheckExit(t *testing.T) {
	for _, tc := range []struct{ name, event, wantError string }{
		{"normal", `{"exit_event":{"exit_code":0,"guest_exit_code":0,"signal":-1}}`, ""},
		{"monitor", `{"MonitorEvent":{"exit_event":{"exit_code":2}}}`, ""},
		{"missing exit code", `{"exit_event":{}}`, "exit code"},
		{"missing exit", `{}`, "exit code"},
		{"guest failed", `{"exit_event":{"exit_code":0,"guest_exit_code":1}}`, "code 1"},
		{"request failed", `{"exit_event":{"exit_code":1,"error":"test-secret"}}`, "code 1"},
		{"killed", `{"exit_event":{"exit_code":0,"guest_signal":9}}`, "abnormally"},
		{"oom", `{"exit_event":{"exit_code":0,"oom_killed":true}}`, "abnormally"},
		{"canceled", `{"exit_event":{"exit_code":0,"requested_stop":true}}`, "abnormally"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `[{"type":"exit","request":%s}]`, tc.event)
			})
			err := client.checkExit(t.Context(), "/abc")
			if (err == nil) != (tc.wantError == "") || (err != nil && (!strings.Contains(err.Error(), tc.wantError) || strings.Contains(err.Error(), "test-secret"))) {
				t.Fatalf("got %v, want %q", err, tc.wantError)
			}
		})
	}
}

func TestRunCleanup(t *testing.T) {
	for _, tc := range []struct{ name, region, wantError string }{
		{"wrong placement", "iad", "iad"},
		{"invalid creation time", "yyz", "creation time"},
		{"cancel before launch", "yyz", "context canceled"},
		{"cancel after launch", "yyz", "context canceled"},
		{"start failed", "yyz", "start probe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case machines:
					if tc.name == "invalid creation time" {
						fmt.Fprint(w, `{"id":"def","region":"yyz","created_at":"test-secret"}`)
						return
					}
					fmt.Fprintf(w, `{"id":"def","region":%q,"created_at":"2026-01-01T00:00:00Z"}`, tc.region)
				case machines + "/def/wait":
					if tc.region != "yyz" {
						t.Error("should have rejected placement")
					}
					if tc.name == "cancel before launch" || r.URL.Query().Get("state") == "destroyed" {
						cancel()
						return
					}
					fmt.Fprint(w, `{"ok":true,"state":"stopped"}`)
				case machines + "/def/start":
					if tc.name == "start failed" {
						http.Error(w, "test-secret", 412)
					}
				case machines + "/def":
					if r.Method != "DELETE" || r.URL.Query().Get("force") != "true" {
						t.Error("expected forced removal")
					}
					http.Error(w, "test-secret", 409)
				default:
					t.Error("unexpected request")
				}
			})
			_, err := client.Run(ctx, "yyz", testPlan)
			if err == nil || !strings.Contains(err.Error(), tc.wantError) || !strings.Contains(err.Error(), "def") || !strings.Contains(err.Error(), "409") || strings.Contains(err.Error(), "test-secret") {
				t.Fatalf("expected safe probe and cleanup errors, got %v", err)
			}
			if ctx.Err() != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("lost cancellation: %v", err)
			}
		})
	}
}
