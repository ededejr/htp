package probe

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const success = `{"startedAt":"2026-12-27T01:02:03Z","url":"https://example.invalid/","status":200,"protocol":"HTTP/2.0","bytes":42,"reused":false,"firstByteNs":5000000,"totalNs":10000000}`

type sampleRunner struct {
	plan   Plan
	region string
}

func (r *sampleRunner) Run(_ context.Context, region string, p Plan) (Batch, error) {
	r.plan, r.region = p, region
	const timeout = `{"startedAt":"2026-12-27T01:02:03.250Z","url":"https://example.invalid/","status":0,"bytes":0,"reused":false,"totalNs":500000000,"error":"timeout"}`
	b, err := DecodeBatch([]byte(success+"\n"+timeout+"\n"), region, p.Count)
	return b, errors.Join(err, errors.New("cleanup failed"))
}

func TestRunPassesCompletePlanAndKeepsMeasurementsOnCleanupError(t *testing.T) {
	p := Plan{
		Target: "https://example.invalid/?a=1&b=two%20words", Protocol: "h2", Count: 2,
		Timeout: 500 * time.Millisecond, Interval: 200 * time.Millisecond, Fresh: true, Compression: true,
	}
	runner := &sampleRunner{}
	rows, err := p.Run(context.Background(), runner, []string{"iad"}, 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("got rows %+v, error %v", rows, err)
	}
	if runner.region != "iad" || runner.plan != p {
		t.Fatalf("unexpected invocation: %+v", runner)
	}
	got := rows[0]
	if got.Region != "iad" || got.Elapsed != 750*time.Millisecond || len(got.Samples) != 2 ||
		got.Successful != 1 || got.New == nil || got.New.FirstByte.P50Ms != 5 || got.New.Total.P50Ms != 10 ||
		got.TransportErrors != 1 || got.Error != "cleanup failed" {
		t.Fatalf("unexpected regional result: %+v", got)
	}
}

func TestRejectMalformedProbeOutput(t *testing.T) {
	for name, output := range map[string]string{
		"invalid JSON":        success[:len(success)-1],
		"unexpected batch":    `{"region":"iad","samples":[]}`,
		"incomplete":          "",
		"extra sample":        success + "\n" + success,
		"missing reused":      strings.Replace(success, `"reused":false,`, "", 1),
		"missing first byte":  strings.Replace(success, `"firstByteNs":5000000,`, "", 1),
		"invalid phase":       strings.Replace(success, `"bytes":`, `"dnsNs":-1,"bytes":`, 1),
		"phase exceeds total": strings.Replace(success, `"totalNs":10000000`, `"totalNs":20`, 1),
		"impossible duration": strings.Replace(success, `"totalNs":10000000`, `"totalNs":9223372036854775807`, 1),
	} {
		if _, err := DecodeBatch([]byte(output), "iad", 1); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := DecodeBatch([]byte(success+"\n"+success), "iad", 2); err == nil {
		t.Error("accepted overlapping samples")
	}
	if _, err := DecodeBatch([]byte(success), "iad", 2); err == nil {
		t.Error("accepted fewer samples than requested")
	}
}

type blockedRunner struct {
	active  atomic.Int32
	started chan struct{}
}

func (r *blockedRunner) Run(ctx context.Context, _ string, _ Plan) (Batch, error) {
	r.active.Add(1)
	defer r.active.Add(-1)
	r.started <- struct{}{}
	<-ctx.Done()
	return Batch{}, ctx.Err()
}

func TestRunCancelsInFlightAndSkipsQueuedRegions(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	plan := Plan{Target: "https://example.invalid", Protocol: "auto", Timeout: time.Second, Count: 2}
	regions := []string{"sjc", "fra", "sin", "nrt"}
	runner := &blockedRunner{started: make(chan struct{}, len(regions))}
	done := make(chan struct{})
	go func() {
		defer close(done)
		results, err := plan.Run(ctx, runner, regions, 2)
		if !errors.Is(err, context.Canceled) || len(results) != len(regions) {
			t.Errorf("expected cancellation and all regional rows: %v %v", err, results)
			return
		}
		for i, row := range results {
			if row.Requested != regions[i] || row.Error == "" || row.Successful != 0 {
				t.Errorf("unclear canceled result %+v", row)
			}
		}
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-runner.started:
		case <-time.After(3 * time.Second):
			t.Fatal("workers failed to start")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("workers failed to stop")
	}
	if runner.active.Load() != 0 || len(runner.started) > 0 {
		t.Fatal("did not join active jobs or started queued jobs")
	}
}

func TestStopBeforeRetainingOversizedResults(t *testing.T) {
	var attempts atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("CF-Ray", strings.Repeat("a", MaxResultBytes/2))
	}))
	defer target.Close()
	p := Plan{Target: target.URL, Protocol: "auto", Timeout: time.Second, Count: 5}
	data, err := p.MeasureJSON(t.Context())
	if !errors.Is(err, ErrResultsTooLarge) || data != nil || attempts.Load() != 2 {
		t.Fatalf("expected to stop on second sample, got %d attempts, %d bytes, %v", attempts.Load(), len(data), err)
	}
}

func TestResultBudgetIncludesJSONEscaping(t *testing.T) {
	// An ampersand costs six bytes in the JSON Lines batch.
	for _, n := range []int{MaxResultBytes/6 - 100, MaxResultBytes/6 + 1} {
		header := strings.Repeat("&", n)
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("CF-Cache-Status", header)
		}))
		p := Plan{Target: target.URL, Protocol: "auto", Timeout: time.Second, Count: 1}
		batch, err := p.Measure(t.Context(), "local")
		target.Close()
		if n*6 > MaxResultBytes {
			if !errors.Is(err, ErrResultsTooLarge) || len(batch.Samples) != 0 {
				t.Fatalf("expected an oversized batch, got %d samples, %v", len(batch.Samples), err)
			}
		} else if err != nil || len(batch.Samples) != 1 || batch.Samples[0].CacheStatus != header {
			t.Fatalf("lost a valid cache header: %v", err)
		}
	}
}
