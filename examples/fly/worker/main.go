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
	var plan probe.Plan
	if err := json.Unmarshal([]byte(os.Getenv("HTP_PLAN")), &plan); err != nil {
		return errors.New("invalid probe plan")
	}

	// MeasureJSON validates the plan before issuing any requests. Failed HTTP
	// attempts are samples too. The controller classifies them after retrieval.
	measure, cancel := context.WithTimeout(ctx, 180*time.Second)
	results, err := plan.MeasureJSON(measure)
	cancel()
	status := http.StatusOK
	if errors.Is(err, probe.ErrResultsTooLarge) {
		// Report the terminal failure privately, without any partial samples.
		status = http.StatusRequestEntityTooLarge
	} else if err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(ctx, 45*time.Second)
	defer stop()
	ln, err := listen("tcp6", netip.AddrPortFrom(ip, probe.ResultPort).String())
	if err != nil {
		return err
	}
	return serve(ctx, ln, digest, status, results)
}

func serve(ctx context.Context, ln net.Listener, digest []byte, status int, results []byte) error {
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
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/results":
			if status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set("Content-Length", strconv.Itoa(len(results)))
			w.Write(results)
		case r.Method == http.MethodPost && r.URL.Path == "/ack":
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
	defer server.Close()
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		// Close can run before Serve has registered the listener. Wait
		// for Serve to release it before returning to the owner.
		server.Close()
		<-done
		return ctx.Err()
	case <-acked:
		// Let the 204 reach the controller before closing the Machine.
		err := server.Shutdown(ctx)
		<-done
		return err
	}
}
