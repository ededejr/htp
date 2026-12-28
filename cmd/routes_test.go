package cmd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRoutesFile(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new", http.StatusFound)
		}
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "urls.txt")
	write := func(last string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(server.URL+"/old\r\n\n"+last), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("https://example.invalid/")
	if out, _, err := invoke("routes", path); err == nil || out != "" || hits.Load() != 0 {
		t.Fatalf("invalid list started a request: %q %v", out, err)
	}
	write(server.URL + "/ok")
	if _, err := PreviewMeasurement([]string{"routes", path}); err == nil || hits.Load() != 0 {
		t.Fatal("accepted a file in a command preview")
	}
	out, diag, err := invoke("routes", path, "--rate", "100")
	if !errors.Is(err, errMeasurements) || diag != "" || hits.Load() != 2 ||
		!strings.Contains(out, server.URL+"/old") || !strings.Contains(out, server.URL+"/ok") || !strings.Contains(out, "302") {
		t.Fatalf("expected a redirect and the next URL, got %q %q %v (%d requests)", out, diag, err, hits.Load())
	}
}

func TestInterruptRouteInput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Interrupt is unavailable on Windows")
	}
	bin := filepath.Join(t.TempDir(), "htp")
	if out, err := exec.Command("go", "build", "-o", bin, "..").CombinedOutput(); err != nil {
		t.Fatalf("build htp: %v\n%s", err, out)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, bin, "routes", "-")
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	// Exceed the pipe buffer so the CLI has started reading. Keep stdin open.
	_, err = io.WriteString(in, strings.Repeat("\n", 192<<10))
	if err == nil {
		err = child.Process.Signal(os.Interrupt)
	}
	if err != nil {
		cancel()
	}
	waitErr := child.Wait()
	var exit *exec.ExitError
	if err != nil || !errors.As(waitErr, &exit) || exit.ExitCode() != 130 {
		t.Fatalf("expected exit 130 before EOF: signal %v, wait %v", err, waitErr)
	}
}
