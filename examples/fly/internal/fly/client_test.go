package fly

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ededejr/htp/examples/fly/internal/probe"
)

const (
	machines   = "/v1/apps/htp-probes/machines"
	sample     = `"url":"https://example.invalid/","protocol":"HTTP/2.0","bytes":4,"firstByteNs":10,"totalNs":20,"reused":false}`
	twoSamples = `{"startedAt":"2026-01-01T00:00:00.1Z","status":200,` + sample + "\n" +
		`{"startedAt":"2026-01-01T00:00:00.12Z","status":503,` + sample + "\n"
)

// Stand in for flyctl. Exercise the real subprocess, socket and credential
// handling without a Fly account or a network route to a Machine.
func TestMain(m *testing.M) {
	if os.Getenv("HTP_FAKE_PROXY_LOG") == "" || filepath.Base(os.Args[0]) != "fly" {
		os.Exit(m.Run())
	}
	want := []string{"proxy", "worker.sock:8080", "fdaa:0:1::2", "--app", "htp-probes", "--watch-stdin", "--quiet"}
	if !slices.Equal(os.Args[1:], want) || os.Getenv("FLY_ACCESS_TOKEN") != "FlyV1 test-secret" ||
		os.Getenv("FLY_API_TOKEN") != "FlyV1 test-secret" || os.Getenv("HTP_PROXY_MODE") == "proxy failed" {
		os.Exit(1)
	}
	ln, err := net.Listen("unix", "worker.sock")
	if err != nil {
		os.Exit(1)
	}
	_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f, err := os.OpenFile(os.Getenv("HTP_FAKE_PROXY_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil || token == "" || token == "FlyV1 test-secret" {
			os.Exit(1)
		}
		fmt.Fprintf(f, "%s %s %x\n", r.Method, r.URL.Path, sha256.Sum256([]byte(token)))
		f.Close()
		mode := os.Getenv("HTP_PROXY_MODE")
		if mode == "plan rejected" {
			if r.Method != "PUT" || r.URL.Path != "/plan" {
				os.Exit(1)
			}
			http.Error(w, "test-secret", http.StatusBadRequest)
			return
		}
		if mode == "redirect" && r.URL.Path == "/results" {
			http.Redirect(w, r, "/other", http.StatusFound)
			return
		}
		if mode == "failed ACK" && r.URL.Path == "/ack" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/ack" {
			w.WriteHeader(204)
			return
		}
		fmt.Fprint(w, twoSamples)
	}))
	os.Exit(1)
}

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fly proxy uses a Unix socket")
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(dir, "fly")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("HTP_FAKE_PROXY_LOG", filepath.Join(dir, "calls"))
	t.Setenv("FLY_ACCESS_TOKEN", "different-token")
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

var testPlan = probe.Plan{
	Target: "https://example.invalid/?a=1&b=2", Count: 2, Protocol: "h2", Timeout: 5 * time.Second,
	Fresh: true, Compression: true, Interval: 25 * time.Millisecond,
}

func TestOneShotRun(t *testing.T) {
	var calls []string
	var digest string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer FlyV1 test-secret" {
			t.Error("missing Machines authorization")
		}
		endpoint := r.Method + " " + strings.TrimPrefix(r.URL.Path, machines)
		calls = append(calls, endpoint)
		switch endpoint {
		case "POST ":
			var create struct {
				Name       string
				Region     string
				SkipLaunch bool `json:"skip_launch"`
				Config     struct {
					Image       string
					AutoDestroy bool `json:"auto_destroy"`
					Restart     struct{ Policy string }
					Services    []any
					Env         map[string]string
					Metadata    map[string]string
					Init        struct{ Exec []string }
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&create); err != nil {
				t.Error(err)
			}
			cfg := create.Config
			var plan probe.Plan
			digest = cfg.Env["HTP_TOKEN_SHA256"]
			if len(digest) != 64 || len(cfg.Env) != 3 || cfg.Env["HTP_REGION"] != "yyz" || json.Unmarshal([]byte(cfg.Env["HTP_PLAN"]), &plan) != nil || !reflect.DeepEqual(plan, testPlan) ||
				create.Region != "yyz" || !create.SkipLaunch || cfg.Image != "registry.fly.io/htp-probes:1" ||
				!cfg.AutoDestroy || cfg.Restart.Policy != "no" || len(cfg.Services) != 0 ||
				!slices.Equal(cfg.Init.Exec, []string{"/htp-worker"}) {
				t.Errorf("unexpected Machine request: %+v", create)
			}
			fmt.Fprintf(w, `{"id":"abc","name":%q,"config":{"metadata":{"htp_probe":%q,"id":"other"}},"region":"yyz","private_ip":"fdaa:0:1::2"}`, create.Name, cfg.Metadata["htp_probe"])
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
		default:
			t.Errorf("unexpected request %s", endpoint)
		}
	})
	rows, err := testPlan.Run(t.Context(), client, []string{"yyz"}, 1)
	if err != nil || len(rows) != 1 || rows[0].Error != "" || rows[0].HTTPErrors != 1 || rows[0].Successful != 1 {
		t.Fatalf("expected both measurements, got %+v, %v", rows, err)
	}
	want := []string{"POST ", "GET /abc/wait stopped", "POST /abc/start", "GET /abc/wait destroyed",
		"GET /abc/wait destroyed"}
	log, err := os.ReadFile(os.Getenv("HTP_FAKE_PROXY_LOG"))
	if err != nil || string(log) != "GET /results "+digest+"\nPOST /ack "+digest+"\n" {
		t.Errorf("missing authenticated GET and ACK: %s %v", log, err)
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("unexpected Machine lifecycle: %v", calls)
	}
}

func TestRecoverUncertainCreate(t *testing.T) {
	for _, tc := range []struct {
		name, reply, list string
		wantDeletes       int
	}{
		{"missing ID", `{"name":"$name",$config}`, "", 1},
		{"duplicate ID", `{"name":"$name",$config,"id":"abc","id":"def"}`, "", 1},
		{"mixed case ID", `{"name":"$name",$config,"id":"abc","ID":"def"}`, "", 1},
		{"escaped ID", `{"name":"$name",$config,"id":"abc","\u0069d":"abc"}`, "", 1},
		{"null ID", `{"name":"$name",$config,"id":"abc","id":null}`, "", 1},
		{"wrong name", `{"id":"abc","name":"other",$config}`, "", 1},
		{"wrong marker", `{"id":"abc","name":"$name","config":{"metadata":{"htp_probe":"other"}}}`, "", 1},
		{"duplicate marker", `{"id":"abc","name":"$name","config":{"metadata":{"htp_probe":"other","htp_probe":"$marker"}}}`, "", 1},
		{"missing config", `{"id":"abc","name":"$name","config":null}`, "", 1},
		{"incomplete reply", `{"name":"$name",$config,"id":"abc"`, "", 1},
		{"cancel during create", "", "", 1},
		{"unconfirmed deletion", `{}`, "", 1},
		{"conflicting matches", `{}`, `[{"name":"$name","id":"owned",$config},{"name":"$name","id":"def",$config}]`, 0},
		{"ambiguous lookup", `{}`, `[{"name":"$name","id":"abc","ID":"owned",$config}]`, 0},
		{"repeated name", `{}`, `[{"name":"other","name":"$name","id":"owned",$config}]`, 0},
		{"reused name", `{}`, `[{"name":"$name","id":"owned","config":{"metadata":{"htp_probe":"other"}}}]`, 0},
		{"wrong name in list", `{}`, `[{"name":"other","id":"owned",$config}]`, 0},
		{"repeated config", `{}`, `[{"name":"$name","id":"owned","config":{},$config}]`, 0},
		{"invalid ID", `{}`, `[{"name":"$name","id":"../other",$config}]`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var name, marker string
			var fields *strings.Replacer
			var deletes, lookups int
			var mu sync.Mutex
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.Method + " " + strings.TrimPrefix(r.URL.Path, machines) {
				case "POST ":
					var create struct {
						Name   string
						Config struct{ Metadata map[string]string }
					}
					if json.NewDecoder(r.Body).Decode(&create) != nil || !strings.HasPrefix(create.Name, "htp-") || name != "" {
						t.Error("expected one named Machine creation")
					}
					name = create.Name
					marker = create.Config.Metadata["htp_probe"]
					if marker == "" || marker == name {
						t.Error("missing independent probe marker")
					}
					config := fmt.Sprintf(`"config":{"metadata":{"htp_probe":%q}}`, marker)
					fields = strings.NewReplacer("$name", name, "$marker", marker, "$config", config)
					if tc.name == "cancel during create" {
						cancel()
						return
					}
					fmt.Fprint(w, fields.Replace(tc.reply))
				case "GET ":
					lookups++
					if r.URL.Query().Get("metadata.htp_probe") != marker {
						t.Error("missing metadata filter")
					}
					if tc.list != "" {
						fmt.Fprint(w, fields.Replace(tc.list))
					} else if tc.name == "missing ID" && lookups == 1 {
						fmt.Fprint(w, `[]`)
					} else {
						fmt.Fprint(w, fields.Replace(`[{"name":"$name","id":"owned",$config}]`))
					}
				case "DELETE /owned":
					deletes++
					if tc.name == "unconfirmed deletion" {
						fmt.Fprint(w, `{"ok":false,"ok":true}`)
					} else {
						fmt.Fprint(w, `{"ok":true}`)
					}
				default:
					t.Errorf("unsafe request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(400)
				}
			})
			_, err := client.Run(ctx, "yyz", testPlan)
			mu.Lock()
			defer mu.Unlock()
			if err == nil || lookups == 0 || deletes != tc.wantDeletes || strings.Contains(err.Error(), "check the app") != (tc.wantDeletes == 0) {
				t.Fatalf("lookups=%d deletes=%d error=%v", lookups, deletes, err)
			}
			if strings.Contains(err.Error(), "did not confirm") != (tc.name == "unconfirmed deletion") {
				t.Errorf("unexpected deletion result: %v", err)
			}
			if ctx.Err() != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("lost cancellation: %v", err)
			}
		})
	}
}

func TestPrivateCreateErrors(t *testing.T) {
	for _, name := range []string{"redirect", "trailer"} {
		t.Run(name, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if name == "redirect" {
					w.Header().Set("Location", "https://%zz/test-secret")
					w.WriteHeader(302)
					return
				}
				conn, rw, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				fmt.Fprint(rw, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n0\r\ntest-secret\r\n\r\n")
				rw.Flush()
			})
			rows, err := testPlan.Run(t.Context(), client, []string{"yyz"}, 1)
			if err != nil || len(rows) != 1 || !strings.Contains(rows[0].Error, "create Fly Machine") || strings.Contains(rows[0].Error, "test-secret") {
				t.Fatalf("expected a safe creation failure, got %+v, %v", rows, err)
			}
		})
	}
}

func TestRunCleanup(t *testing.T) {
	for _, tc := range []struct{ name, region, wantError string }{
		{"wrong placement", "iad", "iad"},
		{"invalid placement", "test-secret", "invalid region"},
		{"duplicate placement", "yyz", "invalid region"},
		{"non-string placement", "invalid", "invalid region"},
		{"conflicting destruction", "yyz", "destroyed"},
		{"malformed redirect after ACK", "yyz", "destroyed"},
		{"public address", "yyz", "private Fly"},
		{"cancel before launch", "yyz", "context canceled"},
		{"cancel after ACK", "yyz", "context canceled"},
		{"failed ACK", "yyz", "502"},
		{"redirect", "yyz", "302"},
		{"start failed", "yyz", "start probe"},
		{"plan rejected", "yyz", "send private plan: HTTP 400"},
		{"proxy failed", "yyz", "fly proxy"},
		{"long socket path", "yyz", "TMPDIR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			t.Setenv("HTP_PROXY_MODE", tc.name)
			plan := testPlan
			if tc.name == "plan rejected" {
				plan = probe.Plan{Args: []string{"https://example.test/", "-H", "X-Test: test-secret", "--json"}}
			}
			if tc.name == "long socket path" {
				dir := filepath.Join(t.TempDir(), strings.Repeat("x", 104))
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMPDIR", dir)
			}
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case machines:
					var create struct {
						Name   string
						Config struct{ Metadata, Env map[string]string }
					}
					body, err := io.ReadAll(r.Body)
					if err != nil || r.Method != "POST" || json.Unmarshal(body, &create) != nil {
						t.Error("expected a create request")
						w.WriteHeader(400)
						return
					}
					if tc.name == "plan rejected" {
						env := create.Config.Env
						if env["HTP_PRIVATE_PLAN"] != "1" || len(env) != 3 || env["HTP_REGION"] != "yyz" ||
							len(env["HTP_TOKEN_SHA256"]) != 64 || strings.Contains(string(body), "example.test") || strings.Contains(string(body), "test-secret") {
							t.Error("exposed a command in the Machine request or omitted private configuration")
						}
					}
					fmt.Fprintf(w, `{"name":%q,"config":{"metadata":{"htp_probe":%q}},`, create.Name, create.Config.Metadata["htp_probe"])
					if tc.name == "non-string placement" {
						fmt.Fprint(w, `"region":7,"id":"def"}`)
						return
					}
					if tc.name == "duplicate placement" {
						fmt.Fprint(w, `"id":"def","region":"iad","region":"yyz","private_ip":"fdaa:0:1::2"}`)
						return
					}
					if tc.name == "public address" {
						fmt.Fprint(w, `"id":"def","region":"yyz","private_ip":"2606:4700::1"}`)
						return
					}
					fmt.Fprintf(w, `"id":"def","region":%q,"private_ip":"fdaa:0:1::2"}`, tc.region)
				case machines + "/def/wait":
					if tc.region != "yyz" || tc.name == "duplicate placement" {
						t.Error("should have rejected placement")
					}
					if r.URL.Query().Get("state") == "destroyed" {
						switch tc.name {
						case "conflicting destruction":
							fmt.Fprint(w, `{"ok":true,"state":"started","state":"destroyed"}`)
							return
						case "malformed redirect after ACK":
							w.Header().Set("Location", "https://%zz/test-secret")
							w.WriteHeader(302)
							return
						}
					}
					if tc.name == "cancel before launch" || r.URL.Query().Get("state") == "destroyed" {
						cancel()
						return
					}
					fmt.Fprint(w, `{"ok":true,"state":"stopped"}`)
				case machines + "/def/start":
					if tc.name == "proxy failed" || tc.name == "long socket path" {
						t.Error("started without proxy")
					}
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
			batch, err := client.Run(ctx, "yyz", plan)
			switch tc.name {
			case "failed ACK", "cancel after ACK", "conflicting destruction", "malformed redirect after ACK":
				if len(batch.Samples) != 2 || batch.Samples[1].Status != 503 {
					t.Fatal("lost validated results after delivery")
				}
			default:
				if len(batch.Samples) != 0 {
					t.Fatal("accepted unverified results")
				}
			}
			if tc.name == "redirect" {
				calls, readErr := os.ReadFile(os.Getenv("HTP_FAKE_PROXY_LOG"))
				if readErr != nil || !strings.HasPrefix(string(calls), "GET /results ") || strings.Count(string(calls), "\n") != 1 {
					t.Fatalf("unexpected requests on redirect: %q %v", calls, readErr)
				}
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantError) || !strings.Contains(err.Error(), "def") || !strings.Contains(err.Error(), "409") || strings.Contains(err.Error(), "test-secret") {
				t.Fatalf("expected safe probe and cleanup errors, got %v", err)
			}
			if ctx.Err() != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("lost cancellation: %v", err)
			}
		})
	}
}
