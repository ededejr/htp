package lib

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestRunLoadTestFixedRequests(t *testing.T) {
	var received atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		received.Add(1)
		if req.URL.Query().Get("id") == "1" {
			http.Error(w, "warmup", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	var observed []Sample
	snapshot, elapsed, err := RunLoadTest(LoadPlan{
		Connections: 4,
		Measure:     MeasureBody,
		Warmup:      1,
		Requests:    20,
		Target:      server.URL,
		Options:     RequestOptions{TagParam: "id"},
		OnSample:    func(s Sample) { observed = append(observed, s) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if elapsed <= 0 || received.Load() != 21 || len(observed) != 20 {
		t.Fatalf("elapsed %s, received %d, observed %d", elapsed, received.Load(), len(observed))
	}
	if snapshot.Connections != 4 || snapshot.Requests != 20 || snapshot.Failures != 0 || snapshot.Statuses["200"] != 20 || snapshot.Bytes != 40 {
		t.Fatalf("unexpected measured totals: %+v", snapshot)
	}
	live := SummarizeSnapshot(snapshot, elapsed)
	replayed := SummarizeSamples(observed, MeasureBody, elapsed)
	if live.Latency != replayed.Latency || live.Successes != 20 || live.Fresh+live.Reused != 20 {
		t.Fatalf("merged statistics %+v differ from observed samples %+v", live, replayed)
	}
}

func TestSummarizeAndCompare(t *testing.T) {
	good := Sample{Status: 200, Bytes: 1024, FirstByte: time.Millisecond, Total: 2 * time.Millisecond}
	slow := Sample{Status: 200, Bytes: 1024, FirstByte: 10 * time.Millisecond, Total: 14 * time.Second, Reused: true}
	bad := Sample{Status: 503, Bytes: 500, Total: time.Millisecond}
	broken := Sample{Status: 200, Error: "body", Bytes: 25, Total: 90 * time.Second}

	samples := []Sample{good, slow, bad, broken}
	left := SummarizeSamples(samples, MeasureBody, 20*time.Second)
	if left.Requests != 4 || left.Successes != 2 || left.Failures != 2 || left.HTTPErrors != 1 || left.TransportErrors != 1 ||
		left.Statuses["200"] != 3 || left.Statuses["503"] != 1 || left.Errors["body"] != 1 {
		t.Fatalf("unexpected outcomes: %+v", left)
	}
	if left.Bytes != 2048 || left.RequestsPerSecond != .2 || left.SuccessesPerSecond != .1 ||
		left.Latency.AverageMs != 7001 || left.Latency.P95Ms != 14000 || left.Fresh != 1 || left.Reused != 1 {
		t.Fatalf("incorrect successful response statistics: %+v", left)
	}
	if first := SummarizeSamples(samples, MeasureHeaders, time.Second); first.Latency.AverageMs != 5.5 || first.Latency.P99Ms != 10 {
		t.Fatalf("incorrect first byte summary: %+v", first)
	}

	right := SummarizeSamples([]Sample{bad, bad, bad, bad}, MeasureBody, 20*time.Second)
	delta := CompareSummaries(left, right)
	if delta.Throughput.Absolute != -.1 || delta.Failures.Delta != 2 {
		t.Fatalf("expected a drop in successful throughput: %+v", delta)
	}
	if text := FormatSummary(right); !strings.Contains(text, "unavailable") || strings.Contains(text, "p95") {
		t.Fatalf("summary for failed requests reported a latency: %s", text)
	}
	for _, summary := range []LoadSummary{left, right} {
		encoded, err := json.Marshal(summary)
		if err != nil {
			t.Fatal(err)
		}
		var report struct {
			Latency *LatencySummary `json:"latency"`
		}
		if err := json.Unmarshal(encoded, &report); err != nil {
			t.Fatal(err)
		}
		if (report.Latency == nil) != (summary.Successes == 0) || (report.Latency != nil && *report.Latency != summary.Latency) {
			t.Fatalf("incorrect JSON latency: %s", encoded)
		}
	}
}

func TestLoadCancellationInterruptsRequestsAndPacing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	}))
	defer server.Close()

	snapshot, _, err := RunLoadTestContext(ctx, LoadPlan{
		Connections: 3,
		Requests:    10,
		Rate:        0.1,
		Measure:     MeasureHeaders,
		Target:      server.URL,
		Options: RequestOptions{
			Timeout: 2 * time.Second,
			OnResponse: func(*http.Response) error {
				cancel()
				return nil
			},
		},
	})
	if !errors.Is(err, context.Canceled) || snapshot.Requests != 1 ||
		snapshot.Statuses["200"] != 1 || snapshot.Errors["canceled"] != 1 || snapshot.Successes != 0 {
		t.Fatalf("expected partial results for one interrupted body, got %+v, %v", snapshot, err)
	}
}

func TestLoadRateSharedAcrossWorkers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	snapshot, elapsed, err := RunLoadTest(LoadPlan{
		Requests: 3, Connections: 100, Rate: 40, Target: server.URL, Measure: MeasureBody,
	})
	if err != nil || snapshot.Connections != 3 || snapshot.Successes != 3 || elapsed < 45*time.Millisecond {
		t.Fatalf("expected three paced requests across three workers, got %+v in %s, %v", snapshot, elapsed, err)
	}
}

func TestLoadSlowWarmupDoesNotBankRatePermits(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			time.Sleep(180 * time.Millisecond)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	// The first warm-up outlasts one 100ms interval. The next two starts
	// must still be paced from the first measured start.
	snapshot, elapsed, err := RunLoadTest(LoadPlan{
		Target: server.URL, Measure: MeasureBody, Connections: 2,
		Rate: 10, Warmup: 1, Requests: 3,
	})
	if err != nil || snapshot.Successes != 3 || elapsed < 190*time.Millisecond {
		t.Fatalf("expected three paced requests, got %d successes in %v: %v", snapshot.Successes, elapsed, err)
	}
}

func TestLoadDurationDrainsMeasuredRequestAfterPacedWarmup(t *testing.T) {
	// The warmup and first measured request are separated by 100 ms, longer
	// than the entire measurement window. The measured body also outlasts it.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Get("id") == "1" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.(http.Flusher).Flush()
		select {
		case <-req.Context().Done():
			return
		case <-time.After(60 * time.Millisecond):
			_, _ = w.Write([]byte("done"))
		}
	}))
	defer server.Close()

	snapshot, _, err := RunLoadTest(LoadPlan{
		Warmup: 1, Duration: 30 * time.Millisecond, Rate: 10,
		Options: RequestOptions{TagParam: "id"}, Measure: MeasureBody, Target: server.URL,
	})
	if err != nil || snapshot.Successes != 1 || snapshot.Bytes != 4 || snapshot.Failures != 0 || snapshot.Reused != 1 {
		t.Fatalf("expected one complete response on the warmed connection, got %+v, %v", snapshot, err)
	}
}

func TestLoadRejectsUnboundedAndInvalidPlans(t *testing.T) {
	for _, plan := range []LoadPlan{
		{},
		{Requests: -1}, {Duration: -1}, {Warmup: -1, Requests: 1},
		{Connections: -1, Requests: 1}, {Connections: 4097, Requests: 1},
		{Rate: math.NaN(), Requests: 1}, {Rate: math.Inf(1), Requests: 1},
		{Rate: math.SmallestNonzeroFloat64, Requests: 1},
	} {
		plan.Measure = MeasureBody
		plan.Target = "http://127.0.0.1"
		if err := validateLoadPlan(plan); err == nil {
			t.Fatalf("accepted invalid load plan: %+v", plan)
		}
	}
}

func TestAutomaticLoadConcurrency(t *testing.T) {
	for requests, want := range map[int]int{1: 1, 10: 1, 11: 2, 20: 2} {
		if got := (LoadPlan{Requests: requests}).workers(); got != want {
			t.Fatalf("%d requests: got %d workers, want %d", requests, got, want)
		}
	}
	if got := (LoadPlan{Rate: 1e-9, Duration: time.Nanosecond}).workers(); got != 1 {
		t.Fatalf("expected one worker for the initial request at a low rate, got %d", got)
	}
}

func BenchmarkSingleWorkerRecorder(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		recorder := newStatsRecorder()
		for j := 0; j < 10; j++ {
			recorder.record(Sample{Status: 200, Total: time.Duration(j+1) * time.Millisecond, Bytes: 1024}, MeasureBody)
		}
		_ = recorder.snapshot()
	}
}

func TestLoadDelayedStartCannotBankPermit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := testClient(t, "http://127.0.0.1/", RequestOptions{})
		client.transport.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("offline") }
		var starts []time.Time
		plan := LoadPlan{Connections: 2, Requests: 2, Rate: 10, OnSample: func(s Sample) { starts = append(starts, s.StartedAt) }}
		pacer := &requestPacer{interval: 100 * time.Millisecond, timer: time.NewTimer(0)}
		defer pacer.timer.Stop()
		time.Sleep(200 * time.Millisecond)
		snap, _ := plan.runPhase(t.Context(), client, pacer, false)
		if snap.Failures != 2 || len(starts) != 2 || starts[1].Sub(starts[0]) != 100*time.Millisecond {
			t.Fatalf("expected two failed attempts 100ms apart: %+v %v", snap, starts)
		}
	})
}

func TestLoadPacingCountsStallsOutsideRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := testClient(t, "http://127.0.0.1/", RequestOptions{})
		client.transport.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("offline") }
		plan := LoadPlan{Connections: 1, Duration: 450 * time.Millisecond, Rate: 10,
			OnSample: func(Sample) { time.Sleep(350 * time.Millisecond) }}
		pacer := &requestPacer{interval: 100 * time.Millisecond, timer: time.NewTimer(0)}
		defer pacer.timer.Stop()
		snap, elapsed := plan.runPhase(t.Context(), client, pacer, false)
		summary := SummarizeSnapshot(snap, elapsed)
		if summary.Requests != 2 || summary.Failures != 2 || summary.Pacing == nil ||
			summary.Pacing.IdealStarts != 5 || summary.Pacing.MaxGapMs != 350 || !strings.Contains(FormatSummary(summary), "2 of 5 possible starts") {
			t.Fatalf("the 700ms elapsed time includes the last callback: %+v", summary)
		}
	})
}

func TestMergeSnapshotsMixedPacing(t *testing.T) {
	paced := LoadSnapshot{Requests: 1, Pacing: &Pacing{IdealStarts: 1}}
	unpaced := LoadSnapshot{Requests: 1}
	for _, pair := range [][]LoadSnapshot{{paced, unpaced}, {unpaced, paced}} {
		merged := MergeSnapshots(pair)
		if merged.Requests != 2 || merged.Pacing != nil {
			t.Fatalf("unpaced starts have no schedule: %+v", merged)
		}
	}
}

func TestLoadSummaryWithAndWithoutObserver(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("n") {
		case "1":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "2":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "3":
			w.Header().Set("Content-Length", "5")
			w.Write([]byte("x"))
		default:
			w.Header().Set("CF-Cache-Status", "HIT")
			w.Write([]byte("ok"))
		}
	}))
	defer server.Close()
	plan := LoadPlan{
		Target: server.URL, Requests: 3, Connections: 1, Measure: MeasureHeaders,
		Options: RequestOptions{TagParam: "n"},
	}
	var observed []Sample
	for _, observe := range []bool{false, true} {
		if observe {
			plan.OnSample = func(s Sample) { observed = append(observed, s) }
		}
		s, _, err := RunLoadTest(plan)
		if err != nil || s.Successes != 1 || s.Reused != 1 || s.Bytes != 2 || s.FastestUs <= 1 ||
			s.HTTPErrors != 1 || s.Errors["body"] != 1 || s.Statuses["200"] != 2 {
			t.Fatalf("observer %t: %+v, %v", observe, s, err)
		}
	}
	if len(observed) != 3 || observed[0].URL != server.URL+"/final" || observed[0].CacheStatus != "HIT" ||
		observed[0].FirstByte <= 0 || observed[0].RemoteAddr == "" || observed[2].ErrorDetail == "" {
		t.Fatalf("incomplete observed samples: %+v", observed)
	}
}

func TestLoadSummaryReplaysBodyAcrossRedirects(t *testing.T) {
	const payload = "sample body"
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != payload || r.Method != http.MethodPost || r.Header.Get("X-Test") != "original" {
			t.Errorf("unexpected %s %s, body %q, header %q, error %v", r.Method, r.URL, body, r.Header.Get("X-Test"), err)
		}
		hits.Add(1)
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/end", http.StatusTemporaryRedirect)
		case "/end":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	plan := LoadPlan{
		Target: server.URL + "/start", Connections: 4, Requests: 24, Measure: MeasureHeaders,
		Options: RequestOptions{Body: payload, Headers: http.Header{"X-Test": {"original"}}},
	}
	s, _, err := RunLoadTestContext(t.Context(), plan)
	if err != nil || hits.Load() != 48 || s.Statuses["204"] != 24 || s.Successes != 24 || s.FastestUs <= 1 {
		t.Fatalf("got %d requests, summary %+v, error %v", hits.Load(), s, err)
	}
}

func BenchmarkLoadSummary(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("CF-Cache-Status", "HIT")
		w.Write([]byte("ok"))
	}))
	defer server.Close()
	plan := LoadPlan{
		Target: server.URL, Measure: MeasureHeaders, Connections: 1,
		Requests: b.N, Warmup: 1,
	}
	b.ReportAllocs()
	b.ResetTimer()
	s, _, err := RunLoadTest(plan)
	b.StopTimer()
	if err != nil || s.Successes != b.N || s.Reused != b.N || s.Bytes != int64(b.N)*2 {
		b.Fatalf("expected %d complete warm requests: %+v, %v", b.N, s, err)
	}
}
