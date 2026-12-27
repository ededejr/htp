// Command htp-worker measures once and holds the batch for private retrieval.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ededejr/htp/examples/fly/internal/probe"
)

func main() {
	// Even net/http diagnostics can include data from the target.
	log.SetOutput(io.Discard)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, net.Listen)
	stop()
	if err != nil {
		os.Exit(1)
	}
}

func run(ctx context.Context, listen func(string, string) (net.Listener, error)) error {
	ip, err := probe.PrivateIP(os.Getenv("FLY_PRIVATE_IP"))
	if err != nil {
		return err
	}
	region := os.Getenv("HTP_REGION")
	regions, err := probe.Regions(region)
	if err != nil || len(regions) != 1 || regions[0] != region || region != os.Getenv("FLY_REGION") {
		return errors.New("invalid probe placement")
	}
	digest, err := hex.DecodeString(os.Getenv("HTP_TOKEN_SHA256"))
	if err != nil || len(digest) != sha256.Size {
		return errors.New("invalid token digest")
	}
	var initial *result
	switch os.Getenv("HTP_PRIVATE_PLAN") {
	case "1":
		if os.Getenv("HTP_PLAN") != "" {
			return errors.New("conflicting probe plans")
		}
	case "":
		// Preserve the original one-shot GET worker's measure-before-bind flow.
		var plan probe.Plan
		if json.Unmarshal([]byte(os.Getenv("HTP_PLAN")), &plan) != nil || plan.Private() {
			return errors.New("invalid probe plan")
		}
		legacy, cancel := context.WithTimeout(ctx, 180*time.Second)
		initial, err = measure(legacy, plan)
		cancel()
		if err != nil {
			return err
		}
	default:
		return errors.New("invalid probe plan")
	}
	ln, err := listen("tcp6", netip.AddrPortFrom(ip, probe.ResultPort).String())
	if err != nil {
		return err
	}
	return serve(ctx, ln, digest, initial)
}

type result struct {
	status      int
	contentType string
	data        []byte
}

func measure(ctx context.Context, plan probe.Plan) (*result, error) {
	data, err := plan.MeasureJSON(ctx)
	if errors.Is(err, probe.ErrResultsTooLarge) {
		return &result{status: http.StatusRequestEntityTooLarge}, nil
	}
	if err != nil {
		return nil, err
	}
	contentType := "application/x-ndjson"
	if len(plan.Args) != 0 {
		contentType = "application/json"
	}
	return &result{status: http.StatusOK, contentType: contentType, data: data}, nil
}

// A lost reply must never repeat a write. Only the first valid submission
// reaches the worker, and retries must match the accepted bytes.
type submission struct {
	mu    sync.Mutex
	hash  *[sha256.Size]byte
	plans chan probe.Plan
}

func (s *submission) put(body io.Reader) int {
	data, err := io.ReadAll(io.LimitReader(body, probe.MaxPlanBytes+1))
	if err != nil {
		return http.StatusBadRequest
	}
	if len(data) > probe.MaxPlanBytes {
		return http.StatusRequestEntityTooLarge
	}
	hash := sha256.Sum256(data)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hash != nil {
		if *s.hash != hash {
			return http.StatusConflict
		}
		return http.StatusNoContent
	}
	var plan probe.Plan
	if json.Unmarshal(data, &plan) != nil || !plan.Private() || plan.Validate() != nil {
		return http.StatusBadRequest
	}
	s.hash = &hash
	s.plans <- plan
	return http.StatusNoContent
}

func serve(ctx context.Context, ln net.Listener, digest []byte, initial *result) error {
	var job submission
	if initial == nil {
		job.plans = make(chan probe.Plan, 1)
	}
	var published atomic.Pointer[result]
	published.Store(initial)
	acked := make(chan struct{})
	ack := sync.OnceFunc(func() { close(acked) })
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		hash := sha256.Sum256([]byte(token))
		if !ok || token == "" || len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare(hash[:], digest) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		out := published.Load()
		switch {
		case job.plans != nil && r.Method == http.MethodPut && r.URL.Path == "/plan":
			w.WriteHeader(job.put(r.Body))
		case r.Method == http.MethodGet && r.URL.Path == "/results":
			if out == nil {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			if out.status != http.StatusOK {
				w.WriteHeader(out.status)
				return
			}
			w.Header().Set("Content-Type", out.contentType)
			w.Header().Set("Content-Length", strconv.Itoa(len(out.data)))
			w.Write(out.data)
		case r.Method == http.MethodPost && r.URL.Path == "/ack":
			if out == nil || out.status != http.StatusOK {
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			ack()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	server := &http.Server{
		Handler: handler, MaxHeaderBytes: 4096,
		ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second,
	}
	done := make(chan error, 1)
	go func() {
		done <- server.Serve(ln)
		close(done)
	}()
	defer func() {
		// Close can run before Serve registers the listener.
		server.Close()
		<-done
	}()
	if initial == nil {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(45 * time.Second):
			return context.DeadlineExceeded
		case plan := <-job.plans:
			// The Machine owns measurement, independent of the PUT connection.
			out, err := measure(ctx, plan)
			if err != nil {
				out = &result{status: http.StatusInternalServerError}
			}
			published.Store(out)
		}
	}
	ctx, stop := context.WithTimeout(ctx, 45*time.Second)
	defer stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-acked:
		// Let the 204 reach the controller before closing the Machine.
		return server.Shutdown(ctx)
	}
}
