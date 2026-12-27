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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ededejr/htp/examples/fly/internal/probe"
	"github.com/ededejr/htp/lib"
)

const testToken = "private-test-token"

func setup(t *testing.T, target string) {
	t.Helper()
	plan, err := json.Marshal(probe.Plan{Target: target, Protocol: "auto", Timeout: time.Second, Count: 2, Fresh: true, Compression: true})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(testToken))
	t.Setenv("HTP_PLAN", string(plan))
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

func TestPrivateResults(t *testing.T) {
	t.Run("complete", func(t *testing.T) { testResults(t, false) })
	t.Run("too large", func(t *testing.T) { testResults(t, true) })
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
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(network, addr string) (net.Listener, error) {
			if network != "tcp6" || addr != "[fdaa:1::2]:8080" || attempts.Load() != 2 {
				t.Errorf("unexpected bind %s %s after %d attempts", network, addr, attempts.Load())
			}
			return ln, nil
		})
	}()
	request := func(method, path, auth string, status int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, "http://"+ln.Addr().String()+path, nil)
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
		if err != nil || resp.StatusCode != status || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got %d with %v, want %d and no-store", method, path, resp.StatusCode, err, status)
		}
		if status == 200 {
			if resp.Header.Get("Content-Length") != strconv.Itoa(len(body)) || resp.Header.Get("Content-Type") != "application/x-ndjson" {
				t.Fatal("missing result metadata")
			}
		} else if len(body) > 0 {
			t.Error("unexpected response data")
		}
		return body
	}
	const auth = "Bearer " + testToken
	request("GET", "/results", "", 401)
	request("GET", "/results", testToken, 401)
	request("POST", "/ack", "Bearer wrong", 401)
	request("GET", "/ack", auth, 404)
	request("POST", "/results", auth, 404)
	if oversized {
		request("GET", "/results", auth, 413)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || attempts.Load() != 2 {
			t.Fatalf("unexpected oversize handling: %v after %d attempts", err, attempts.Load())
		}
		return
	}
	first := request("GET", "/results", auth, 200)
	if !bytes.Equal(first, request("GET", "/results", auth, 200)) || attempts.Load() != 2 {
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
	request("POST", "/ack", auth, 204)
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
	if err := serve(ctx, ln, nil, http.StatusOK, nil); !errors.Is(err, want) {
		t.Fatalf("expected %v, got %v", want, err)
	}
	if err := ln.Close(); !errors.Is(err, net.ErrClosed) {
		t.Error("worker left listener open")
	}
}
