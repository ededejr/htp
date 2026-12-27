package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
