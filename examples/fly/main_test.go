package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ededejr/htp/examples/fly/internal/probe"
)

func invoke(args ...string) (string, string, error) {
	root := newCommand()
	var out, stderr bytes.Buffer
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&stderr)
	err := root.Execute()
	return out.String(), stderr.String(), err
}

func TestDryRunAndValidation(t *testing.T) {
	target := "https://example.invalid"
	out, _, err := invoke(target, "--dry-run", "--json")
	var report globalReport
	if err != nil || json.Unmarshal([]byte(out), &report) != nil || !report.DryRun || len(report.Regions) != 6 || report.Results != nil {
		t.Fatalf("%s %v", out, err)
	}
	for _, args := range [][]string{
		{target, "--dry-run", "--regions", "iad,iad"},
		{target, "--dry-run", "--timeout", "2m", "-n", "2"},
		{target, "--dry-run", "--local", "--regions", "iad"},
		{"https://user:secret@example.com", "--dry-run"},
		{target + ":65536", "--dry-run"},
		{target + "/?q=" + strings.Repeat("&", 22000), "--dry-run"},
		{target + "?q=two words", "--dry-run"},
	} {
		if out, _, err := invoke(args...); err == nil || out != "" {
			t.Fatalf("accepted bad flags: %v", args)
		}
	}
}

// Keep the regional decoder compatible with the ordinary CLI, including exit 2.
type testRunner struct{ binary string }

func (r testRunner) Run(ctx context.Context, region string, plan probe.Plan) (probe.Batch, error) {
	switch region {
	case "fra":
		return probe.Batch{}, errors.New("no capacity")
	case "sin":
		return probe.DecodeBatch([]byte("truncated"), region, plan.Count)
	}
	out, err := exec.CommandContext(ctx, r.binary, plan.Target, "--count", strconv.Itoa(plan.Count),
		"--json", "--interval", plan.Interval.String(), "--timeout", plan.Timeout.String()).Output()
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 2) {
		return probe.Batch{}, err
	}
	return probe.DecodeBatch(out, region, plan.Count)
}

func TestRegionalProbePreservesPartialResults(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "htp")
	if out, err := exec.Command("go", "build", "-o", binary, "../..").CombinedOutput(); err != nil {
		t.Fatalf("build htp: %v\n%s", err, out)
	}
	var n atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("k") != "two words" {
			t.Error("URL changed")
		}
		if n.Add(1)%3 == 0 {
			w.WriteHeader(503)
		}
		io.WriteString(w, "ok")
	}))
	defer server.Close()
	p := probe.Plan{Target: server.URL + "?k=two%20words", Count: 3, Timeout: time.Second, Protocol: "auto"}
	rows, err := p.Run(context.Background(), testRunner{binary}, []string{"fra", "iad", "sin"}, 2)
	if err != nil || len(rows) != 3 {
		t.Fatalf("expected partial results: %+v %v", rows, err)
	}
	if rows[0].Error != "no capacity" || rows[2].Error == "" || rows[2].Successful != 0 {
		t.Fatalf("invalid regions: %+v", rows)
	}
	if got := rows[1]; got.Region != "iad" || got.Successful != 2 || got.New == nil || got.Reused == nil || got.HTTPErrors != 1 || len(got.Samples) != 3 {
		t.Fatalf("bad regional summary: %+v", got)
	}
	out, _, err := invoke(p.Target, "--local", "-n", "3", "--interval", "0s", "--json")
	if !errors.Is(err, errMeasurements) || !strings.Contains(out, `"region":"local"`) {
		t.Fatalf("%s %v", out, err)
	}
}

func TestCommandPreflightAndPrivateOutput(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, _ := io.ReadAll(r.Body)
		if r.Method != "PATCH" || r.Header.Get("X-Test") != "private-header" || string(body) != "private-body" {
			t.Error("command changed in transit")
		}
		w.WriteHeader(422)
		w.Write([]byte{0x00, 0xfa, 0xff})
	}))
	defer server.Close()
	args := []string{"--", server.URL, "-X", "PATCH", "-H", "X-Test: private-header", "-d", "private-body"}
	out, diag, err := invoke(append([]string{"--json", "--dry-run"}, args...)...)
	if err != nil || !json.Valid([]byte(out)) || strings.Contains(out, "private-") || strings.Contains(out, server.URL) || diag != "" || requests.Load() != 0 {
		t.Fatalf("unsafe dry run %s %s %v", out, diag, err)
	}
	for _, bad := range [][]string{
		{"--local", "--"}, {"--local", "--", "--help"}, {"--local", "--count", "2", "--", server.URL},
		{"--local", server.URL, "--", server.URL}, {"--local", "--", "compare", server.URL, "invalid", "-d", "private-body"},
		{"--local", "--", server.URL, "--duration", "private-body"},
	} {
		out, diag, err := invoke(bad...)
		if err == nil || out != "" || diag != "" || strings.Contains(err.Error(), "private-") || requests.Load() != 0 {
			t.Fatalf("accepted or leaked invalid command %q %q %v", out, diag, err)
		}
	}
	out, diag, err = invoke(append([]string{"--local", "--json"}, args...)...)
	var report globalReport
	if !errors.Is(err, errMeasurements) || diag != "" || requests.Load() != 1 || strings.Contains(out, "private-") || json.Unmarshal([]byte(out), &report) != nil || len(report.Results) != 1 {
		t.Fatalf("invalid report %s %v", out, err)
	}
	result := report.Results[0].Command
	if result == nil || result.ExitCode != 2 || !bytes.HasSuffix(result.Stdout, []byte{0x00, 0xfa, 0xff}) {
		t.Fatalf("lost failed binary output: %v", result)
	}
}

func TestRegionalCommandsKeepNativeJSON(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer server.Close()
	for _, args := range [][]string{
		{server.URL, "--json"}, {"bench", server.URL, "-n", "2", "--json"}, {"loadtest", server.URL, "-n", "2", "--json"}, {"compare", server.URL, server.URL, "-n", "1", "--rounds", "2", "--json"},
	} {
		out, diag, err := invoke(append([]string{"--local", "--"}, args...)...)
		if err != nil || diag != "" || !json.Valid([]byte(out)) {
			t.Fatalf("%v: %v %q %q", args, err, out, diag)
		}
	}
	if requests.Load() != 9 {
		t.Fatalf("got %d requests, want 9", requests.Load())
	}
}

func TestRoutePassesStayOnOriginAndStopOnThrottle(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.RequestURI {
		case "/one":
			http.Redirect(w, r, "/unplanned", 302)
		case "/two?q=a%20b":
			w.WriteHeader(200)
		case "/stop":
			w.WriteHeader(429)
		default:
			t.Errorf("unexpected request %s", r.RequestURI)
		}
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "routes.txt")
	run := func(lines string) globalReport {
		if err := os.WriteFile(path, []byte(lines), 0600); err != nil {
			t.Fatal(err)
		}
		out, _, err := invoke("--local", "--urls", path, "--rate", "100", "--passes", "2", "--json")
		var report globalReport
		if errors.Is(err, errMeasurements) {
			if json.Unmarshal([]byte(out), &report) != nil || len(report.Results) != 1 {
				t.Fatalf("bad report %s", out)
			}
		} else if err == nil || out != "" {
			t.Fatalf("expected invalid list or HTTP failure: %v %s", err, out)
		}
		return report
	}
	for _, bad := range []string{"https://example.invalid/", "http://user@example.invalid/", "bad", server.URL + "/one#fragment"} {
		run(server.URL + "/one\n" + bad)
		if hits.Load() != 0 {
			t.Fatal("contacted target before full validation")
		}
	}
	list := server.URL + "/one\r\n\n" + server.URL + "/two?q=a%20b\n"
	report := run(list)
	if len(report.Results) == 0 {
		t.Fatal("no route results")
	}
	r := report.Results[0]
	if hits.Load() != 4 || r.Successful != 2 || r.HTTPErrors != 2 || r.Reused == nil || r.Reused.Count != 2 || len(r.Samples) != 4 {
		t.Fatalf("unexpected samples: %+v", r)
	}
	for i, s := range r.Samples {
		if i > 0 && s.StartedAt.Sub(r.Samples[i-1].StartedAt) < 8*time.Millisecond {
			t.Fatal("route starts were not paced")
		}
	}
	report = run(list + server.URL + "/stop")
	if len(report.Results) == 0 || len(report.Results[0].Samples) != 3 || hits.Load() != 7 {
		t.Fatalf("failed to stop at 429: %+v", report)
	}
}

func TestCommandPreviewUsesSelectedCommand(t *testing.T) {
	out, _, err := invoke("--dry-run", "--json", "--", "--json", "bench", "https://example.invalid", "-n", "7")
	if err != nil || !strings.Contains(out, `"operation":"bench"`) || !strings.Contains(out, `"count":7`) || strings.Contains(out, "example.invalid") {
		t.Fatalf("incorrect preview %s %v", out, err)
	}
}
