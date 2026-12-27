package fly

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var logCreated = time.Date(2026, 1, 1, 0, 0, 0, 12345, time.UTC)

const (
	logFields = `"url":"https://example.invalid/","protocol":"HTTP/2.0","bytes":4,"firstByteNs":10,"totalNs":20,"reused":false}`
	earlyLine = `{"startedAt":"2026-01-01T00:00:00.1Z","status":200,` + logFields
	lateLine  = `{"startedAt":"2026-01-01T00:00:00.12Z","status":503,` + logFields
)

func fixtureRecord(id, instance, region, provider, message string) string {
	return fmt.Sprintf(`{"id":%q,"attributes":{"instance":%q,"region":%q,"meta":{"event":{"provider":%q}},"message":%q}}`,
		id, instance, region, provider, message)
}

func fixturePage(next string, records ...string) string {
	return fmt.Sprintf(`{"data":[%s],"meta":{"next_token":%q}}`, strings.Join(records, ","), next)
}

func TestLogsCollectSamples(t *testing.T) {
	first := fixtureRecord("b", "abc", "yyz", "app", earlyLine)
	last := fixtureRecord("a", "abc", "yyz", "app", lateLine)
	const start = "1767225599000012345" // One second before creation, in Unix nanoseconds.
	const next = "1767225601537938102"
	initial := fixturePage(next, last,
		fixtureRecord("x", "abc", "yyz", "runner", earlyLine),
		fixtureRecord("y", "abc", "yyz", "app", "INFO Starting init"),
		fixtureRecord("z", "other", "yyz", "app", earlyLine),
		fixtureRecord("w", "abc", "iad", "app", earlyLine))
	for _, tc := range []struct {
		name, initial, secondToken, secondPage string
	}{
		{"overlapping pages", initial, next, fixturePage("", last, first)},
		{"late arrival", fixturePage("", last), start, fixturePage("", last, first)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.Method != "GET" || r.URL.Path != "/api/v1/apps/htp-probes/logs" ||
					q.Get("instance") != "abc" || r.Header.Get("Authorization") != "FlyV1 test-secret" {
					t.Error("expected authenticated GET for the probe Machine")
				}
				cursor, page := start, tc.initial
				if calls.Add(1) > 1 {
					cursor, page = tc.secondToken, tc.secondPage
				}
				if q.Get("next_token") != cursor {
					t.Errorf("unexpected cursor %q, want %q", q.Get("next_token"), cursor)
				}
				fmt.Fprint(w, page)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			got, err := client.logs(ctx, "abc", "yyz", logCreated, 2)
			if err != nil || calls.Load() < 2 || strings.TrimSuffix(string(got), "\n") != earlyLine+"\n"+lateLine {
				t.Fatalf("expected chronological JSON lines, got %q, %v", got, err)
			}
		})
	}
}

func TestLogsRejectUnusableOutput(t *testing.T) {
	first := fixtureRecord("1", "abc", "yyz", "app", earlyLine)
	const detail = "provider-private test-secret"
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"missing sample", 200, fixturePage("")},
		{"missing ID", 200, fixturePage("", fixtureRecord("", "abc", "yyz", "app", earlyLine))},
		{"extra sample", 200, fixturePage("", first, fixtureRecord("2", "abc", "yyz", "app", lateLine))},
		{"conflicting ID", 200, fixturePage("", first, fixtureRecord("1", "abc", "yyz", "app", lateLine))},
		{"malformed sample", 200, fixturePage("", fixtureRecord("1", "abc", "yyz", "app", "{"+detail))},
		{"missing timestamp", 200, fixturePage("", fixtureRecord("1", "abc", "yyz", "app", "{}"))},
		{"malformed page", 200, "{" + detail},
		{"provider error", 403, detail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			got, err := client.logs(ctx, "abc", "yyz", logCreated, 1)
			if errors.Is(err, context.DeadlineExceeded) != (tc.name == "missing sample") {
				t.Error("only a missing sample should wait for the deadline")
			}
			if len(got) != 0 || err == nil || strings.Contains(err.Error(), "provider-private") ||
				strings.Contains(err.Error(), "test-secret") {
				t.Fatal("expected a sanitized error with no samples")
			}
		})
	}
}

func TestRetryOnlyLogReads(t *testing.T) {
	var calls atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/apps/htp-probes/logs" {
			t.Error("unexpected replay")
		}
		switch calls.Add(1) {
		case 1:
			http.Error(w, "busy", http.StatusTooManyRequests)
		case 2:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		default:
			fmt.Fprint(w, fixturePage("", fixtureRecord("1", "abc", "yyz", "app", earlyLine)))
		}
	})
	got, err := client.logs(t.Context(), "abc", "yyz", logCreated, 1)
	if err != nil || string(got) != earlyLine+"\n" || calls.Load() != 3 {
		t.Fatalf("unexpected retry result %q, %v", got, err)
	}
}

func TestLogsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
			t.Error("request was not canceled")
		}
	})
	if _, err := client.logs(ctx, "abc", "yyz", logCreated, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
}
