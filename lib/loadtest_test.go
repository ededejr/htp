package lib

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRunLoadTestFixedRequests(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/plain")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("ok"))
	}))
	defer server.Close()

	snapshot, elapsed, err := RunLoadTest(LoadPlan{
		Connections: 4,
		Measure:     MeasureBody,
		Requests:    20,
		Target:      server.URL,
	})
	if err != nil {
		t.Fatalf("RunLoadTest returned error: %v", err)
	}

	if elapsed <= 0 {
		t.Fatalf("expected positive elapsed time, got %s", elapsed)
	}

	if snapshot.Requests != 20 {
		t.Fatalf("expected 20 requests, got %d", snapshot.Requests)
	}

	if snapshot.Failures != 0 {
		t.Fatalf("expected zero failures, got %d", snapshot.Failures)
	}

	if snapshot.Statuses["200"] != 20 {
		t.Fatalf("expected 20 200 responses, got %d", snapshot.Statuses["200"])
	}
}

func TestSummarizeAndCompare(t *testing.T) {
	left := SummarizeSnapshot(LoadSnapshot{
		Bytes:          100,
		Failures:       0,
		FastestUs:      1000,
		Histogram:      [][2]int{{10, 1}, {20, 1}},
		Requests:       2,
		SlowestUs:      2000,
		Statuses:       map[string]int{"200": 2},
		Errors:         map[string]int{},
		TotalLatencyUs: 3000,
	}, 100*time.Millisecond)

	right := SummarizeSnapshot(LoadSnapshot{
		Bytes:          200,
		Failures:       1,
		FastestUs:      500,
		Histogram:      [][2]int{{10, 1}, {30, 1}},
		Requests:       2,
		SlowestUs:      3000,
		Statuses:       map[string]int{"200": 1, "500": 1},
		Errors:         map[string]int{"timeout": 1},
		TotalLatencyUs: 3500,
	}, 100*time.Millisecond)

	delta := CompareSummaries(left, right)
	if delta.Throughput.Absolute != 0 {
		t.Fatalf("expected equal throughput, got %+v", delta.Throughput)
	}

	if delta.Failures.Delta != 1 {
		t.Fatalf("expected failure delta of 1, got %+v", delta.Failures)
	}

	if left.Latency.P95Ms <= 0 || right.Latency.P95Ms <= 0 {
		t.Fatalf("expected percentile latency to be populated")
	}
}
