package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ededejr/htp/examples/fly/internal/probe"
	"github.com/ededejr/htp/lib"
)

const (
	testToken = "private-test-token"
	auth      = "Bearer " + testToken
)

func setup(t *testing.T, target string) {
	t.Helper()
	plan, err := json.Marshal(probe.Plan{Target: target, Protocol: "auto", Timeout: time.Second, Count: 2, Fresh: true, Compression: true})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(testToken))
	t.Setenv("HTP_PLAN", string(plan))
	t.Setenv("HTP_PRIVATE_PLAN", "")
	t.Setenv("HTP_TOKEN_SHA256", hex.EncodeToString(digest[:]))
	t.Setenv("HTP_REGION", "iad")
	t.Setenv("FLY_REGION", "iad")
	t.Setenv("FLY_PRIVATE_IP", "fdaa:1::2")
}

func TestRejectConfigurationBeforeMeasurement(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("invalid configuration reached the target")
	}))
	defer target.Close()
	setup(t, target.URL)
	for _, tc := range []struct{ key, value string }{
		{"FLY_PRIVATE_IP", "::"}, {"FLY_PRIVATE_IP", "::1"}, {"FLY_PRIVATE_IP", "2001:db8::1"},
		{"FLY_REGION", "fra"}, {"HTP_REGION", ""},
		{"HTP_TOKEN_SHA256", ""}, {"HTP_TOKEN_SHA256", "ab"}, {"HTP_TOKEN_SHA256", strings.Repeat("z", 64)},
		{"HTP_PLAN", "{"}, {"HTP_PLAN", "{}"},
		{"HTP_PRIVATE_PLAN", "1"}, {"HTP_PLAN", `{"args":["` + target.URL + `"]}`},
	} {
		t.Run(tc.key, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			if err := run(t.Context(), func(string, string) (net.Listener, error) {
				t.Fatal("unexpected listener")
				return nil, nil
			}); err == nil {
				t.Error("accepted invalid configuration")
			}
		})
	}
}

func installHTP(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("go", "build", "-o", filepath.Join(dir, "htp"), "../../..").CombinedOutput(); err != nil {
		t.Fatalf("build htp: %v\n%s", err, out)
	}
	t.Setenv("PATH", dir)
}

func TestMissingCLIStopsBeforeSending(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected request without htp") }))
	defer target.Close()
	t.Setenv("PATH", t.TempDir())
	for _, p := range []probe.Plan{
		{Target: target.URL, Count: 1, Protocol: "auto", Timeout: time.Second},
		{Args: []string{target.URL, "-d", "private"}},
	} {
		if got, err := measure(t.Context(), p); err == nil || got != nil || strings.Contains(err.Error(), "private") {
			t.Errorf("missing CLI: %v", err)
		}
	}
}

func TestInstalledCommands(t *testing.T) {
	installHTP(t)
	const payload = "a b & $HOME; *"
	var writes atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			writes.Add(1)
			b, err := io.ReadAll(r.Body)
			if err != nil || string(b) != payload {
				t.Error("changed request body")
			}
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte{0, 255})
		}
	}))
	defer target.Close()
	for _, args := range [][]string{
		{target.URL, "-d", payload},
		{"bench", target.URL, "-v", "--json", "-n", "2"},
		{"loadtest", target.URL, "--json", "-n", "2"},
		{"compare", target.URL, target.URL, "--json", "-n", "1"},
	} {
		p := probe.Plan{Args: args}
		data, err := p.Exec(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		b, err := p.Decode(data, "iad")
		if err != nil {
			t.Fatal(err)
		}
		result := b.Command
		if args[0] == target.URL {
			if result.ExitCode != 2 || !bytes.HasSuffix(result.Stdout, []byte{0, 255}) || writes.Load() != 1 {
				t.Fatal("lost failed POST result")
			}
		} else if result.ExitCode != 0 || !json.Valid(result.Stdout) || (args[0] == "bench") != (len(result.Stderr) > 0) {
			t.Errorf("invalid %s output", args[0])
		}
	}
}

func TestCancelInstalledCommand(t *testing.T) {
	installHTP(t)
	started, stopped := make(chan struct{}), make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(stopped)
	}))
	defer target.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := (probe.Plan{Args: []string{target.URL}}).Exec(ctx); done <- err }()
	timeout := time.After(5 * time.Second)
	select {
	case <-started:
	case <-timeout:
		t.Fatal("request did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
	case <-timeout:
		t.Fatal("worker did not reap htp")
	}
	select {
	case <-stopped:
	case <-timeout:
		t.Fatal("request still active")
	}
}

func TestInstalledRoutes(t *testing.T) {
	installHTP(t)
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		want := []string{"/b?x=2", "/a", "/c", "/c", "/b?x=2", "/a"}
		if n > int32(len(want)) || r.RequestURI != want[n-1] {
			t.Errorf("unexpected route %d: %s", n, r.RequestURI)
		}
		if n == 6 {
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer target.Close()
	p := probe.Plan{Routes: []string{target.URL + "/a", target.URL + "/b?x=2", target.URL + "/c"}, Count: 9, Seed: 42, Rate: 100, Protocol: "auto", Timeout: time.Second}
	data, err := p.Exec(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	batch, err := p.Decode(data, "iad")
	if err != nil || len(batch.Samples) != 6 || batch.Samples[5].Status != 429 || hits.Load() != 6 {
		t.Fatalf("expected a verified six-sample prefix, got %d samples and %d requests: %v", len(batch.Samples), hits.Load(), err)
	}
}

func TestPrivateResults(t *testing.T) {
	installHTP(t)
	t.Run("complete", func(t *testing.T) { testResults(t, false) })
	t.Run("too large", func(t *testing.T) { testResults(t, true) })
}

type workerRequest func(method, path, auth string, data []byte, statuses ...int) []byte

func startWorker(t *testing.T, ctx context.Context, attempts *atomic.Int32, beforeBind int32, contentType string) (workerRequest, <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(network, addr string) (net.Listener, error) {
			if network != "tcp6" || addr != "[fdaa:1::2]:8080" || attempts.Load() != beforeBind {
				t.Errorf("unexpected bind %s %s after %d attempts", network, addr, attempts.Load())
			}
			return ln, nil
		})
	}()
	request := func(method, path, auth string, data []byte, statuses ...int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, "http://"+ln.Addr().String()+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Close = true // Reconnect for each read.
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || !slices.Contains(statuses, resp.StatusCode) || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got %d with %v, want %v and no-store", method, path, resp.StatusCode, err, statuses)
		}
		if resp.StatusCode == 200 {
			if resp.Header.Get("Content-Length") != strconv.Itoa(len(body)) || resp.Header.Get("Content-Type") != contentType {
				t.Fatal("missing result metadata")
			}
		} else if len(body) > 0 {
			t.Error("unexpected response data")
		}
		return body
	}
	return request, done
}

func TestPrivatePlanRunsOnce(t *testing.T) {
	installHTP(t)
	var attempts atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if r.Method != "POST" || err != nil || string(body) != "payload" {
			t.Error("expected the submitted write")
		}
		if attempts.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			w.WriteHeader(http.StatusCreated)
		case <-r.Context().Done():
		}
	}))
	defer target.Close()
	setup(t, target.URL)
	t.Setenv("HTP_PLAN", "")
	t.Setenv("HTP_PRIVATE_PLAN", "1")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, done := startWorker(t, ctx, &attempts, 0, "application/json")
	plan := probe.Plan{Args: []string{target.URL, "-d", "payload", "--json"}}
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	request("PUT", "/plan", "Bearer wrong", data, 401)
	request("PUT", "/plan", auth, []byte("{"), 400)
	request("PUT", "/plan", auth, []byte(`{"args":["--invalid","sensitive"]}`), 400)
	request("PUT", "/plan", auth, append(bytes.Repeat([]byte(" "), probe.MaxPlanBytes), data...), 413)
	request("PUT", "/plan", auth, data, 204)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("write did not start")
	}
	request("PUT", "/plan", auth, data, 204)
	request("PUT", "/plan", auth, bytes.Replace(data, []byte("payload"), []byte("changed"), 1), 409)
	request("GET", "/results", auth, nil, 202)
	request("POST", "/ack", auth, nil, 409)
	close(release)
	var first []byte
	for len(first) == 0 {
		first = request("GET", "/results", auth, nil, 202, 200)
	}
	b, err := plan.Decode(first, "iad")
	var sample lib.Sample
	if err != nil || b.Command == nil || b.Command.ExitCode != 0 || json.Unmarshal(b.Command.Stdout, &sample) != nil || sample.Status != 201 {
		t.Fatalf("missing POST result: %v", err)
	}
	request("PUT", "/plan", auth, data, 204)
	if !bytes.Equal(first, request("GET", "/results", auth, nil, 200)) {
		t.Error("results changed after retry")
	}
	request("POST", "/ack", auth, nil, 204)
	if err := <-done; err != nil || attempts.Load() != 1 {
		t.Fatalf("expected one POST and a clean exit, got %d and %v", attempts.Load(), err)
	}
}

func testResults(t *testing.T, oversized bool) {
	var attempts atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if r.Header.Get("Accept-Encoding") != "gzip" {
			t.Error("missing compression option")
		}
		if oversized {
			w.Header().Set("CF-Ray", strings.Repeat("a", 1<<20))
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer target.Close()
	setup(t, target.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, done := startWorker(t, ctx, &attempts, 2, "application/x-ndjson")
	request("GET", "/results", "", nil, 401)
	request("GET", "/results", testToken, nil, 401)
	request("POST", "/ack", "Bearer wrong", nil, 401)
	request("GET", "/ack", auth, nil, 404)
	request("POST", "/results", auth, nil, 404)
	request("PUT", "/plan", auth, nil, 404)
	if oversized {
		request("GET", "/results", auth, nil, 413)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || attempts.Load() != 2 {
			t.Fatalf("unexpected oversize handling: %v after %d attempts", err, attempts.Load())
		}
		return
	}
	first := request("GET", "/results", auth, nil, 200)
	if !bytes.Equal(first, request("GET", "/results", auth, nil, 200)) || attempts.Load() != 2 {
		t.Fatal("reconnecting changed the results or repeated the probe")
	}
	lines := bytes.Split(first, []byte("\n"))
	if len(lines) != 3 || len(lines[2]) != 0 {
		t.Fatal("expected two newline-terminated samples")
	}
	for _, line := range lines[:2] {
		var sample lib.Sample
		if json.Unmarshal(line, &sample) != nil || sample.Status != 503 || sample.StartedAt.IsZero() || sample.Reused {
			t.Errorf("expected a failed request on a fresh connection: %+v", sample)
		}
	}
	request("POST", "/ack", auth, nil, 204)
	if err := <-done; err != nil {
		t.Fatalf("acknowledged batch should exit successfully: %v", err)
	}
}

func TestUnacknowledgedResultsExpire(t *testing.T) {
	t.Run("expired", func(t *testing.T) { checkWorkerShutdown(t, context.DeadlineExceeded) })
	t.Run("canceled before serve", func(t *testing.T) { checkWorkerShutdown(t, context.Canceled) })
}

func checkWorkerShutdown(t *testing.T, want error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if want == context.Canceled {
		cancel()
	}
	if err := serve(ctx, ln, nil, &result{status: http.StatusOK}); !errors.Is(err, want) {
		t.Fatalf("expected %v, got %v", want, err)
	}
	if err := ln.Close(); !errors.Is(err, net.ErrClosed) {
		t.Error("worker left listener open")
	}
}
