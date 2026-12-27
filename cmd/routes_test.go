package cmd

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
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
