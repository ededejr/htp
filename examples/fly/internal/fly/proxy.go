package fly

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/ededejr/htp/examples/fly/internal/probe"
)

// Each proxy forwards one private Unix socket to one Machine over WireGuard.
// There is no local TCP listener, public service or app-wide DNS selection.
type tunnel struct {
	client *http.Client
	done   <-chan struct{}
	close  func()
}

func (c *Client) proxy(ctx context.Context, flyPath string, ip netip.Addr) (*tunnel, error) {
	dir, err := os.MkdirTemp("", "htp-")
	if err != nil {
		return nil, err
	}
	// flyctl binds by relative name, but our dialer needs the full path.
	// Leave room for the terminator in macOS's 104-byte sockaddr_un field.
	const socket = "worker.sock"
	path := filepath.Join(dir, socket)
	if len(path) >= 104 {
		os.RemoveAll(dir)
		return nil, errors.New("private socket path too long, set TMPDIR to a shorter path")
	}
	ctx, stop := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, flyPath, "proxy", fmt.Sprintf("%s:%d", socket, probe.ResultPort),
		ip.String(), "--app", c.app, "--watch-stdin", "--quiet")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "FLY_API_TOKEN="+c.token, "FLY_ACCESS_TOKEN="+c.token)
	// watch-stdin also closes the proxy if the controller dies abruptly.
	stdin, err := cmd.StdinPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		stop()
		os.RemoveAll(dir)
		return nil, fmt.Errorf("start fly proxy: %w", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", path)
		},
		DisableCompression: true,
	}
	t := &tunnel{
		client: &http.Client{
			Transport: tr, Timeout: 6 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		done: done,
		close: func() {
			tr.CloseIdleConnections()
			stdin.Close()
			stop()
			<-done
			os.RemoveAll(dir)
		},
	}
	// Do not depend on human-readable flyctl output for readiness.
	ready, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			// Closing the tunnel cancels ready, so inspect it first.
			err := ready.Err()
			t.close()
			if err != nil {
				return nil, fmt.Errorf("start fly proxy: %w", err)
			}
			return nil, errors.New("fly proxy exited during setup, check WireGuard access to the probe app")
		case <-ready.Done():
			t.close()
			return nil, fmt.Errorf("start fly proxy: %w", ready.Err())
		case <-tick.C:
			if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
				return t, nil
			}
		}
	}
}
