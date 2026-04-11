package lib

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type MeasureMode string

const (
	MeasureBody    MeasureMode = "body"
	MeasureHeaders MeasureMode = "headers"
)

const (
	latencyBucketUs    = 100
	latencyBucketCount = 100_001
	overflowBucket     = latencyBucketCount - 1
	statusCodeCount    = 600
)

type LoadPlan struct {
	Connections int
	Duration    time.Duration
	Measure     MeasureMode
	Requests    int
	Target      string
	Verbose     bool
}

type LoadSnapshot struct {
	Bytes          int64          `json:"bytes"`
	Errors         map[string]int `json:"errors"`
	Failures       int            `json:"failures"`
	FastestUs      int64          `json:"fastestUs"`
	Histogram      [][2]int       `json:"histogram"`
	Requests       int            `json:"requests"`
	SlowestUs      int64          `json:"slowestUs"`
	Statuses       map[string]int `json:"statuses"`
	TotalLatencyUs int64          `json:"totalLatencyUs"`
}

type LoadSummary struct {
	Bytes             int64          `json:"bytes"`
	BytesPerSecond    float64        `json:"bytesPerSecond"`
	DurationMs        float64        `json:"durationMs"`
	Errors            map[string]int `json:"errors"`
	Failures          int            `json:"failures"`
	Latency           LatencySummary `json:"latency"`
	Requests          int            `json:"requests"`
	RequestsPerSecond float64        `json:"requestsPerSecond"`
	Statuses          map[string]int `json:"statuses"`
}

type LatencySummary struct {
	AverageMs float64 `json:"averageMs"`
	FastestMs float64 `json:"fastestMs"`
	P50Ms     float64 `json:"p50Ms"`
	P90Ms     float64 `json:"p90Ms"`
	P95Ms     float64 `json:"p95Ms"`
	P99Ms     float64 `json:"p99Ms"`
	P999Ms    float64 `json:"p999Ms"`
	SlowestMs float64 `json:"slowestMs"`
}

type SummaryDelta struct {
	Absolute float64  `json:"absolute"`
	Left     float64  `json:"left"`
	Percent  *float64 `json:"percent"`
	Right    float64  `json:"right"`
}

type FailureDelta struct {
	Delta int `json:"delta"`
	Left  int `json:"left"`
	Right int `json:"right"`
}

type CompareSummary struct {
	AverageLatency SummaryDelta `json:"averageLatency"`
	Failures       FailureDelta `json:"failures"`
	P95Latency     SummaryDelta `json:"p95Latency"`
	P99Latency     SummaryDelta `json:"p99Latency"`
	Throughput     SummaryDelta `json:"throughput"`
}

type statsRecorder struct {
	byteCount      int64
	errors         map[string]int
	failureCount   int
	fastestUs      int64
	firstStatus    int
	histogram      []uint32
	highestBucket  int
	lastStatus     int
	requestCount   int
	slowestUs      int64
	statuses       []int
	totalLatencyUs int64
}

func DefaultConnections() int {
	connections := runtime.GOMAXPROCS(0) * 16
	if connections < 128 {
		return 128
	}

	if connections > 256 {
		return 256
	}

	return connections
}

func RunLoadTest(plan LoadPlan) (LoadSnapshot, time.Duration, error) {
	if err := validateLoadPlan(plan); err != nil {
		return LoadSnapshot{}, 0, err
	}

	startedAt := time.Now()
	deadline := startedAt.Add(plan.Duration)
	hasDeadline := plan.Duration > 0
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{KeepAlive: 30 * time.Second, Timeout: 30 * time.Second}).DialContext,
		DisableCompression:    true,
		ForceAttemptHTTP2:     true,
		IdleConnTimeout:       90 * time.Second,
		MaxConnsPerHost:       plan.Connections * 2,
		MaxIdleConns:          plan.Connections * 4,
		MaxIdleConnsPerHost:   plan.Connections * 2,
		ResponseHeaderTimeout: 30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
	}

	executeRequest := createLoadExecutor(client, plan)
	var issued atomic.Uint64
	snapshots := make(chan LoadSnapshot, plan.Connections)
	var wg sync.WaitGroup

	for workerID := 0; workerID < plan.Connections; workerID++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()

			recorder := newStatsRecorder()
			for {
				if hasDeadline && time.Now().After(deadline) {
					break
				}

				sequence := issued.Add(1)
				if plan.Requests > 0 && int(sequence) > plan.Requests {
					break
				}

				executeRequest(recorder, id, sequence)
			}

			snapshots <- recorder.snapshot()
		}(workerID)
	}

	wg.Wait()
	close(snapshots)

	collected := make([]LoadSnapshot, 0, plan.Connections)
	for snapshot := range snapshots {
		collected = append(collected, snapshot)
	}

	return MergeSnapshots(collected), time.Since(startedAt), nil
}

func MergeSnapshots(snapshots []LoadSnapshot) LoadSnapshot {
	merged := LoadSnapshot{
		Errors:    map[string]int{},
		FastestUs: 0,
		Histogram: [][2]int{},
		Statuses:  map[string]int{},
	}
	histogram := map[int]int{}

	for _, snapshot := range snapshots {
		merged.Bytes += snapshot.Bytes
		merged.Failures += snapshot.Failures
		merged.Requests += snapshot.Requests
		merged.TotalLatencyUs += snapshot.TotalLatencyUs

		if merged.FastestUs == 0 || (snapshot.FastestUs > 0 && snapshot.FastestUs < merged.FastestUs) {
			merged.FastestUs = snapshot.FastestUs
		}

		if snapshot.SlowestUs > merged.SlowestUs {
			merged.SlowestUs = snapshot.SlowestUs
		}

		for status, count := range snapshot.Statuses {
			merged.Statuses[status] += count
		}

		for errName, count := range snapshot.Errors {
			merged.Errors[errName] += count
		}

		for _, bucket := range snapshot.Histogram {
			histogram[bucket[0]] += bucket[1]
		}
	}

	if len(histogram) > 0 {
		keys := make([]int, 0, len(histogram))
		for key := range histogram {
			keys = append(keys, key)
		}
		sort.Ints(keys)
		merged.Histogram = make([][2]int, 0, len(keys))
		for _, key := range keys {
			merged.Histogram = append(merged.Histogram, [2]int{key, histogram[key]})
		}
	}

	return merged
}

func SummarizeSnapshot(snapshot LoadSnapshot, elapsed time.Duration) LoadSummary {
	elapsedSeconds := elapsed.Seconds()
	averageUs := 0.0
	if snapshot.Requests > 0 {
		averageUs = float64(snapshot.TotalLatencyUs) / float64(snapshot.Requests)
	}

	return LoadSummary{
		Bytes:          snapshot.Bytes,
		BytesPerSecond: safeRate(float64(snapshot.Bytes), elapsedSeconds),
		DurationMs:     float64(elapsed) / float64(time.Millisecond),
		Errors:         snapshot.Errors,
		Failures:       snapshot.Failures,
		Latency: LatencySummary{
			AverageMs: averageUs / 1000,
			FastestMs: float64(snapshot.FastestUs) / 1000,
			P50Ms:     percentile(snapshot, 0.5) / 1000,
			P90Ms:     percentile(snapshot, 0.9) / 1000,
			P95Ms:     percentile(snapshot, 0.95) / 1000,
			P99Ms:     percentile(snapshot, 0.99) / 1000,
			P999Ms:    percentile(snapshot, 0.999) / 1000,
			SlowestMs: float64(snapshot.SlowestUs) / 1000,
		},
		Requests:          snapshot.Requests,
		RequestsPerSecond: safeRate(float64(snapshot.Requests), elapsedSeconds),
		Statuses:          snapshot.Statuses,
	}
}

func CompareSummaries(left, right LoadSummary) CompareSummary {
	return CompareSummary{
		AverageLatency: delta(left.Latency.AverageMs, right.Latency.AverageMs),
		Failures: FailureDelta{
			Delta: right.Failures - left.Failures,
			Left:  left.Failures,
			Right: right.Failures,
		},
		P95Latency: delta(left.Latency.P95Ms, right.Latency.P95Ms),
		P99Latency: delta(left.Latency.P99Ms, right.Latency.P99Ms),
		Throughput: delta(left.RequestsPerSecond, right.RequestsPerSecond),
	}
}

func FormatSummary(summary LoadSummary) string {
	return strings.Join([]string{
		"Summary:",
		fmt.Sprintf("  requests: %d", summary.Requests),
		fmt.Sprintf("  failed: %d", summary.Failures),
		fmt.Sprintf("  duration: %s", formatMs(summary.DurationMs)),
		fmt.Sprintf("  throughput: %.1f req/s", summary.RequestsPerSecond),
		fmt.Sprintf("  bandwidth: %s/s", formatBytes(float64(summary.BytesPerSecond))),
		"  latency:",
		fmt.Sprintf("    average: %s", formatMs(summary.Latency.AverageMs)),
		fmt.Sprintf("    fastest: %s", formatMs(summary.Latency.FastestMs)),
		fmt.Sprintf("    slowest: %s", formatMs(summary.Latency.SlowestMs)),
		fmt.Sprintf("    p50: %s", formatMs(summary.Latency.P50Ms)),
		fmt.Sprintf("    p90: %s", formatMs(summary.Latency.P90Ms)),
		fmt.Sprintf("    p95: %s", formatMs(summary.Latency.P95Ms)),
		fmt.Sprintf("    p99: %s", formatMs(summary.Latency.P99Ms)),
		fmt.Sprintf("    p999: %s", formatMs(summary.Latency.P999Ms)),
		"  status codes:",
		formatCountMap(summary.Statuses),
		"  errors:",
		formatCountMap(summary.Errors),
	}, "\n")
}

func FormatCompare(leftLabel string, left LoadSummary, rightLabel string, right LoadSummary, deltaSummary CompareSummary) string {
	return strings.Join([]string{
		"Compare:",
		fmt.Sprintf("  left: %s", leftLabel),
		indent(FormatSummary(left), 4),
		fmt.Sprintf("  right: %s", rightLabel),
		indent(FormatSummary(right), 4),
		"  delta (right vs left):",
		fmt.Sprintf("    throughput: %s", formatDelta(deltaSummary.Throughput, "req/s")),
		fmt.Sprintf("    average latency: %s", formatDelta(deltaSummary.AverageLatency, "ms")),
		fmt.Sprintf("    p95 latency: %s", formatDelta(deltaSummary.P95Latency, "ms")),
		fmt.Sprintf("    p99 latency: %s", formatDelta(deltaSummary.P99Latency, "ms")),
		fmt.Sprintf("    failures: %d -> %d (%+d)", deltaSummary.Failures.Left, deltaSummary.Failures.Right, deltaSummary.Failures.Delta),
	}, "\n")
}

func ParseMeasureMode(value string) (MeasureMode, error) {
	switch MeasureMode(value) {
	case MeasureBody:
		return MeasureBody, nil
	case MeasureHeaders:
		return MeasureHeaders, nil
	default:
		return "", fmt.Errorf("invalid measure %q; expected headers or body", value)
	}
}

func createLoadExecutor(client *http.Client, plan LoadPlan) func(recorder *statsRecorder, workerID int, sequence uint64) {
	if plan.Measure == MeasureHeaders {
		return createHeaderExecutor(client, plan)
	}

	return createBodyExecutor(client, plan)
}

func createBodyExecutor(client *http.Client, plan LoadPlan) func(recorder *statsRecorder, workerID int, sequence uint64) {
	target := plan.Target

	return func(recorder *statsRecorder, workerID int, sequence uint64) {
		startedAt := time.Now()
		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
		if err != nil {
			recorder.recordFailure(err, time.Since(startedAt))
			return
		}

		response, err := client.Do(request)
		if err != nil {
			recorder.recordFailure(err, time.Since(startedAt))
			return
		}
		defer response.Body.Close()

		bytes, err := io.Copy(io.Discard, response.Body)
		if err != nil {
			recorder.recordFailure(err, time.Since(startedAt))
			return
		}

		latency := time.Since(startedAt)
		recorder.recordResponse(response.StatusCode, latency, bytes)
		if plan.Verbose {
			fmt.Printf("[w%d] %s %s\n", workerID+1, response.Status, latency.Round(time.Microsecond))
		}
	}
}

func createHeaderExecutor(client *http.Client, plan LoadPlan) func(recorder *statsRecorder, workerID int, sequence uint64) {
	target := plan.Target

	return func(recorder *statsRecorder, workerID int, sequence uint64) {
		startedAt := time.Now()
		firstByte := time.Duration(0)

		trace := &httptrace.ClientTrace{
			GotFirstResponseByte: func() {
				firstByte = time.Since(startedAt)
			},
		}

		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
		if err != nil {
			recorder.recordFailure(err, time.Since(startedAt))
			return
		}
		request = request.WithContext(httptrace.WithClientTrace(request.Context(), trace))

		response, err := client.Do(request)
		if err != nil {
			recorder.recordFailure(err, time.Since(startedAt))
			return
		}
		defer response.Body.Close()

		bytes, err := io.Copy(io.Discard, response.Body)
		if err != nil {
			recorder.recordFailure(err, time.Since(startedAt))
			return
		}

		latency := firstByte
		if latency <= 0 {
			latency = time.Since(startedAt)
		}

		recorder.recordResponse(response.StatusCode, latency, bytes)
		if plan.Verbose {
			fmt.Printf("[w%d] %s %s\n", workerID+1, response.Status, latency.Round(time.Microsecond))
		}
	}
}

func newStatsRecorder() *statsRecorder {
	return &statsRecorder{
		errors:      map[string]int{},
		fastestUs:   0,
		firstStatus: statusCodeCount,
		histogram:   make([]uint32, latencyBucketCount),
		lastStatus:  0,
		statuses:    make([]int, statusCodeCount),
	}
}

func (s *statsRecorder) recordFailure(err error, latency time.Duration) {
	s.recordLatency(latency)
	s.failureCount++
	s.errors[errorKey(err)]++
}

func (s *statsRecorder) recordLatency(latency time.Duration) {
	latencyUs := latency.Microseconds()
	if latencyUs < 1 {
		latencyUs = 1
	}

	bucket := int(latencyUs / latencyBucketUs)
	if bucket > overflowBucket {
		bucket = overflowBucket
	}

	s.requestCount++
	s.totalLatencyUs += latencyUs
	if s.fastestUs == 0 || latencyUs < s.fastestUs {
		s.fastestUs = latencyUs
	}
	if latencyUs > s.slowestUs {
		s.slowestUs = latencyUs
	}
	s.histogram[bucket]++
	if bucket > s.highestBucket {
		s.highestBucket = bucket
	}
}

func (s *statsRecorder) recordResponse(status int, latency time.Duration, bytes int64) {
	s.recordLatency(latency)
	s.byteCount += bytes

	if status >= 0 && status < statusCodeCount {
		s.statuses[status]++
		if status < s.firstStatus {
			s.firstStatus = status
		}
		if status > s.lastStatus {
			s.lastStatus = status
		}
	}
}

func (s *statsRecorder) snapshot() LoadSnapshot {
	histogram := make([][2]int, 0)
	for bucket := 0; bucket <= s.highestBucket; bucket++ {
		count := s.histogram[bucket]
		if count > 0 {
			histogram = append(histogram, [2]int{bucket, int(count)})
		}
	}

	statuses := map[string]int{}
	if s.firstStatus < statusCodeCount {
		for status := s.firstStatus; status <= s.lastStatus; status++ {
			if s.statuses[status] > 0 {
				statuses[fmt.Sprintf("%d", status)] = s.statuses[status]
			}
		}
	}

	errors := make(map[string]int, len(s.errors))
	for key, count := range s.errors {
		errors[key] = count
	}

	return LoadSnapshot{
		Bytes:          s.byteCount,
		Errors:         errors,
		Failures:       s.failureCount,
		FastestUs:      s.fastestUs,
		Histogram:      histogram,
		Requests:       s.requestCount,
		SlowestUs:      s.slowestUs,
		Statuses:       statuses,
		TotalLatencyUs: s.totalLatencyUs,
	}
}

func delta(left, right float64) SummaryDelta {
	var percent *float64
	if left != 0 {
		value := ((right - left) / left) * 100
		percent = &value
	}

	return SummaryDelta{
		Absolute: right - left,
		Left:     left,
		Percent:  percent,
		Right:    right,
	}
}

func errorKey(err error) string {
	if err == nil {
		return "Error"
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return errorKey(urlErr.Err)
	}

	return fmt.Sprintf("%T", err)
}

func formatBytes(value float64) string {
	if value < 1024 {
		return fmt.Sprintf("%.0f B", value)
	}

	if value < 1024*1024 {
		return fmt.Sprintf("%.1f KiB", value/1024)
	}

	return fmt.Sprintf("%.1f MiB", value/1024/1024)
}

func formatCountMap(values map[string]int) string {
	if len(values) == 0 {
		return "    - none"
	}

	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		lines = append(lines, fmt.Sprintf("    - %s: %d", key, values[key]))
	}

	return strings.Join(lines, "\n")
}

func formatDelta(delta SummaryDelta, unit string) string {
	absolute := fmt.Sprintf("%+.1f %s", delta.Absolute, unit)
	if unit == "ms" {
		absolute = fmt.Sprintf("%+.2f %s", delta.Absolute, unit)
	}

	percent := "n/a"
	if delta.Percent != nil {
		percent = fmt.Sprintf("%+.1f%%", *delta.Percent)
	}

	return fmt.Sprintf("%s, %s", absolute, percent)
}

func formatMs(value float64) string {
	if value < 10 {
		return fmt.Sprintf("%.2fms", value)
	}

	return fmt.Sprintf("%.1fms", value)
}

func indent(text string, spaces int) string {
	prefix := strings.Repeat(" ", spaces)
	lines := strings.Split(text, "\n")
	for index, line := range lines {
		lines[index] = prefix + line
	}
	return strings.Join(lines, "\n")
}

func percentile(snapshot LoadSnapshot, quantile float64) float64 {
	if snapshot.Requests == 0 {
		return 0
	}

	target := int(math.Ceil(float64(snapshot.Requests) * quantile))
	if target < 1 {
		target = 1
	}
	seen := 0
	for _, bucket := range snapshot.Histogram {
		seen += bucket[1]
		if seen >= target {
			if bucket[0] >= overflowBucket {
				return float64(overflowBucket * latencyBucketUs)
			}
			return float64(bucket[0]*latencyBucketUs + latencyBucketUs/2)
		}
	}

	return float64(snapshot.SlowestUs)
}

func safeRate(value, seconds float64) float64 {
	if seconds == 0 {
		return 0
	}
	return value / seconds
}

func validateLoadPlan(plan LoadPlan) error {
	if plan.Target == "" {
		return errors.New("missing target URL")
	}

	parsed, err := url.Parse(plan.Target)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("invalid target URL %q", plan.Target)
	}

	if plan.Connections < 1 {
		return errors.New("connections must be at least 1")
	}

	if plan.Requests < 0 {
		return errors.New("requests cannot be negative")
	}

	if plan.Duration < 0 {
		return errors.New("duration cannot be negative")
	}

	if plan.Measure != MeasureBody && plan.Measure != MeasureHeaders {
		return fmt.Errorf("invalid measure %q", plan.Measure)
	}

	return nil
}
