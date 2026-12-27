package fly

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testTunnel(t *testing.T, h http.HandlerFunc) *tunnel {
	t.Helper()
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp", server.Listener.Addr().String())
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &tunnel{client: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func TestInterruptedReadRetriesBeforeAck(t *testing.T) {
	var reads, acks atomic.Int32
	tun := testTunnel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key" {
			t.Error("missing authorization")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /results":
			w.Header().Set("Content-Length", fmt.Sprint(len(twoSamples)))
			if reads.Add(1) == 1 {
				fmt.Fprint(w, twoSamples[:40])
				return
			}
			fmt.Fprint(w, twoSamples)
		case "POST /ack":
			if reads.Load() != 2 {
				t.Error("ACK before complete read")
			}
			acks.Add(1)
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected request %q", r.URL)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	b, err := tun.collect(ctx, "key", "iad", testPlan)
	if err != nil || len(b.Samples) != 2 || reads.Load() != 2 || acks.Load() != 1 {
		t.Fatalf("read %d times, ACK %d, samples %d, err %v", reads.Load(), acks.Load(), len(b.Samples), err)
	}
}

func TestOnlyAckValidResults(t *testing.T) {
	for _, name := range []string{"redirect", "wrong key", "oversize", "missing sample", "bad data", "lost ACK"} {
		t.Run(name, func(t *testing.T) {
			var acks atomic.Int32
			tun := testTunnel(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ack" {
					acks.Add(1)
					w.WriteHeader(502)
					return
				}
				if r.URL.Path != "/results" {
					t.Error("followed redirect")
				}
				switch name {
				case "redirect":
					w.Header().Set("Location", "/other")
					w.WriteHeader(302)
				case "wrong key":
					http.Error(w, "sensitive", 401)
				case "oversize":
					w.Header().Set("Content-Length", "2097153")
				case "missing sample":
					fmt.Fprint(w, strings.Split(twoSamples, "\n")[0])
				case "bad data":
					fmt.Fprint(w, "sensitive")
				case "lost ACK":
					fmt.Fprint(w, twoSamples)
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			b, err := tun.collect(ctx, "sensitive", "iad", testPlan)
			if err == nil || errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "sensitive") {
				t.Fatalf("expected safe error, got %v", err)
			}
			if name == "lost ACK" {
				if acks.Load() != 1 || len(b.Samples) != 2 {
					t.Error("lost verified results")
				}
			} else if acks.Load() != 0 || len(b.Samples) != 0 {
				t.Error("acknowledged or used invalid results")
			}
		})
	}
}
