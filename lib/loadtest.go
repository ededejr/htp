package lib

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MeasureMode selects the latency included in a successful request's statistics.
type MeasureMode string

const (
	MeasureBody    MeasureMode = "body"
	MeasureHeaders MeasureMode = "headers"
)

const latencyBucketUs = 100

// LoadPlan bounds concurrent requests by count, duration, or whichever comes first.
// Zero connections selects automatic concurrency. Warmup requests share the same
// client and rate limit but are excluded from observations and elapsed time.
type LoadPlan struct {
	Connections int
	Duration    time.Duration
	Measure     MeasureMode
	Requests    int
	Target      string
	Options     RequestOptions
	Warmup      int
	Rate        float64 // Starts per second across workers. Zero disables pacing.
	Verbose     bool
	// OnSample runs serially after each measured attempt. Slow callbacks
	// can reduce throughput.
	OnSample func(Sample)
}

// LoadSnapshot stores counts for all attempts and a sparse histogram for
// completed 2xx responses. Each histogram pair is a 100 µs bucket index and count.
type LoadSnapshot struct {
	Bytes           int64          `json:"bytes"`
	Errors          map[string]int `json:"errors"`
	Connections     int            `json:"connections,omitempty"`
	Failures        int            `json:"failures"`
	HTTPErrors      int            `json:"httpErrors"`
	TransportErrors int            `json:"transportErrors"`
	Successes       int            `json:"successes"`
	Fresh           int            `json:"fresh"`
	Reused          int            `json:"reused"`
	FastestUs       int64          `json:"fastestUs"`
	Histogram       [][2]int       `json:"histogram"`
	Requests        int            `json:"requests"`
	SlowestUs       int64          `json:"slowestUs"`
	Statuses        map[string]int `json:"statuses"`
	TotalLatencyUs  int64          `json:"totalLatencyUs"`
	Pacing          *Pacing        `json:"pacing,omitempty"`
}

// Pacing compares actual starts (Requests) with an ideal schedule. MaxGapMs
// is the longest interval between consecutive admissions in the same run.
type Pacing struct {
	IdealStarts int64   `json:"idealStarts"`
	MaxGapMs    float64 `json:"maxGapMs,omitempty"`
}

// LoadSummary distinguishes attempts from successful responses. Latency and
// byte counts describe only completed 2xx responses.
type LoadSummary struct {
	Bytes              int64          `json:"bytes"`
	BytesPerSecond     float64        `json:"bytesPerSecond"`
	DurationMs         float64        `json:"durationMs"`
	Errors             map[string]int `json:"errors"`
	Connections        int            `json:"connections,omitempty"`
	Failures           int            `json:"failures"`
	HTTPErrors         int            `json:"httpErrors"`
	TransportErrors    int            `json:"transportErrors"`
	Successes          int            `json:"successes"`
	Fresh              int            `json:"fresh"`
	Reused             int            `json:"reused"`
	Latency            LatencySummary `json:"latency"`
	Pacing             *Pacing        `json:"pacing,omitempty"`
	Requests           int            `json:"requests"`
	SuccessesPerSecond float64        `json:"successesPerSecond"`
	RequestsPerSecond  float64        `json:"requestsPerSecond"`
	Statuses           map[string]int `json:"statuses"`
}

// LatencySummary gives latency in milliseconds, or null in JSON when no
// successful response was observed.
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

// MarshalJSON preserves the distinction between unavailable and fast. The
// recorder rounds each observed timing up to at least one microsecond.
func (s LatencySummary) MarshalJSON() ([]byte, error) {
	if s.FastestMs == 0 {
		return []byte("null"), nil
	}
	type timings LatencySummary
	return json.Marshal(timings(s))
}

// SummaryDelta compares the right run to the left, omitting percent for a zero baseline.
type SummaryDelta struct {
	Absolute float64  `json:"absolute"`
	Left     float64  `json:"left"`
	Percent  *float64 `json:"percent"`
	Right    float64  `json:"right"`
}

// FailureDelta compares absolute failure counts.
type FailureDelta struct {
	Delta int `json:"delta"`
	Left  int `json:"left"`
	Right int `json:"right"`
}

// CompareSummary compares successful throughput and latency and total failures.
type CompareSummary struct {
	AverageLatency SummaryDelta `json:"averageLatency"`
	Failures       FailureDelta `json:"failures"`
	P95Latency     SummaryDelta `json:"p95Latency"`
	P99Latency     SummaryDelta `json:"p99Latency"`
	Throughput     SummaryDelta `json:"throughput"`
}

// DefaultConnections gives the automatic concurrency ceiling for a load test.
func DefaultConnections() int {
	connections := runtime.GOMAXPROCS(0) * 16
	if connections > 256 {
		return 256
	}
	return connections
}

func (plan LoadPlan) workers() int {
	workers := plan.Connections
	if workers == 0 {
		workers = DefaultConnections()
		// Aim for ten requests per worker so a small probe can reuse connections.
		if plan.Requests > 0 && 1+(plan.Requests-1)/10 < workers {
			workers = 1 + (plan.Requests-1)/10
		}
	}
	if plan.Requests > 0 && workers > plan.Requests {
		workers = plan.Requests
	}
	if plan.Rate > 0 && plan.Duration > 0 {
		starts := math.Max(1, math.Ceil(plan.Rate*plan.Duration.Seconds()))
		if starts < float64(workers) {
			workers = int(starts)
		}
	}
	return workers
}

// RunLoadTest runs a load test with no external cancellation.
func RunLoadTest(plan LoadPlan) (LoadSnapshot, time.Duration, error) {
	return RunLoadTestContext(context.Background(), plan)
}

// RunLoadTestContext stops issuing requests at the duration limit and drains
// in-flight requests under their individual timeouts. Canceling ctx interrupts
// active requests and returns partial measured results with ctx.Err().
func RunLoadTestContext(ctx context.Context, plan LoadPlan) (LoadSnapshot, time.Duration, error) {
	if err := validateLoadPlan(plan); err != nil {
		return LoadSnapshot{}, 0, err
	}
	plan.Connections = plan.workers()
	client, err := NewClient(plan.Target, plan.Options, plan.Connections)
	if err != nil {
		return LoadSnapshot{}, 0, err
	}
	defer client.Close()
	// This client belongs to one run. Keep the full trace for callers
	// observing samples or responses, including verbose CLI output.
	client.summaryOnly = plan.OnSample == nil && !plan.Verbose && plan.Options.OnResponse == nil

	var pacer *requestPacer
	if plan.Rate > 0 {
		interval := time.Duration(math.Ceil(float64(time.Second) / plan.Rate))
		pacer = &requestPacer{interval: interval, timer: time.NewTimer(0)}
		defer pacer.timer.Stop()
	}
	if plan.Warmup > 0 {
		plan.runPhase(ctx, client, pacer, true)
		// Wait out the last warm-up interval outside the measured window.
		// Arm the next interval only when the first measured worker starts.
		if pacer != nil {
			select {
			case <-ctx.Done():
				return LoadSnapshot{}, 0, ctx.Err()
			case <-pacer.timer.C:
				pacer.timer.Reset(0)
			}
		}
		if err := ctx.Err(); err != nil {
			return LoadSnapshot{}, 0, err
		}
	}
	snapshot, elapsed := plan.runPhase(ctx, client, pacer, false)
	return snapshot, elapsed, ctx.Err()
}

// A single timer paces the entire pool. Restart it when a worker actually
// takes a slot so a slow request cannot bank ticks and trigger a burst.
type requestPacer struct {
	mu       sync.Mutex
	interval time.Duration
	timer    *time.Timer
	starts   int
	last     time.Time
	maxGap   time.Duration
}

func (p *requestPacer) next(ctx context.Context) int {
	select {
	case <-ctx.Done():
		return 0
	case <-p.timer.C:
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	deadline, timed := ctx.Deadline()
	if ctx.Err() != nil || (timed && !now.Before(deadline)) {
		return 0
	}
	if p.starts > 0 {
		p.maxGap = max(p.maxGap, now.Sub(p.last))
	}
	p.starts++
	p.last = now
	p.timer.Reset(p.interval)
	return p.starts
}

func (plan LoadPlan) runPhase(ctx context.Context, client *Client, pacer *requestPacer, warmup bool) (LoadSnapshot, time.Duration) {
	count, duration, offset := plan.Requests, plan.Duration, plan.Warmup
	workers := plan.Connections
	if warmup {
		count, duration, offset = plan.Warmup, 0, 0
		if workers > count {
			workers = count
		}
	}

	var issued atomic.Uint64
	var output sync.Mutex
	var wg sync.WaitGroup
	recorders := make([]*statsRecorder, workers)
	start := time.Now()
	schedule := ctx
	if pacer != nil {
		pacer.starts, pacer.maxGap = 0, 0
	}
	if pacer != nil && duration > 0 {
		var stop context.CancelFunc
		schedule, stop = context.WithDeadline(ctx, start.Add(duration))
		defer stop()
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if !warmup {
				recorders[id] = newStatsRecorder()
			}
			for {
				n := int(issued.Add(1))
				if count > 0 && n > count {
					return
				}
				if pacer != nil {
					// Assign tags on admission, not in worker scheduling order.
					n = pacer.next(schedule)
					if n == 0 {
						return
					}
				} else if ctx.Err() != nil || (duration > 0 && time.Since(start) >= duration) {
					return
				}

				sample := client.Do(ctx, offset+n, nil)
				if warmup {
					continue
				}
				recorders[id].record(sample, plan.Measure)
				if plan.OnSample != nil || plan.Verbose {
					output.Lock()
					if plan.OnSample != nil {
						plan.OnSample(sample)
					} else {
						fmt.Fprintf(os.Stderr, "[w%d] %d %s %s\n", id+1, sample.Status, sample.Total, sample.Error)
					}
					output.Unlock()
				}
			}
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)
	if warmup {
		return LoadSnapshot{}, elapsed
	}
	snapshots := make([]LoadSnapshot, workers)
	for i, recorder := range recorders {
		snapshots[i] = recorder.snapshot()
		snapshots[i].Connections = 1
	}
	snapshot := snapshots[0]
	if workers > 1 {
		snapshot = MergeSnapshots(snapshots)
	}
	if pacer != nil {
		ideal := int64(count)
		if duration > 0 {
			// One immediate start, then one every interval strictly before the deadline.
			slots := 1 + int64((duration-1)/pacer.interval)
			if count == 0 || slots < ideal {
				ideal = slots
			}
		}
		snapshot.Pacing = &Pacing{IdealStarts: ideal, MaxGapMs: float64(pacer.maxGap) / float64(time.Millisecond)}
	}
	return snapshot, elapsed
}

// Validate checks a workload without dialing the target or consulting the local proxy.
func (plan LoadPlan) Validate() error {
	if err := validateLoadPlan(plan); err != nil {
		return err
	}
	return plan.Options.ValidateTarget(plan.Target)
}

func validateLoadPlan(plan LoadPlan) error {
	switch {
	case plan.Connections < 0 || plan.Connections > 4096:
		return errors.New("connections must be between 0 (auto) and 4096")
	case plan.Requests < 0 || plan.Duration < 0 || plan.Warmup < 0:
		return errors.New("requests, duration and warmup must be non-negative")
	case plan.Requests == 0 && plan.Duration == 0:
		return errors.New("provide a positive request count or duration")
	case plan.Rate < 0 || math.IsNaN(plan.Rate) || plan.Rate > float64(time.Second) ||
		(plan.Rate > 0 && float64(time.Second)/plan.Rate >= float64(math.MaxInt64)):
		return errors.New("rate must be zero or a positive, representable number of requests per second")
	}
	_, err := ParseMeasureMode(string(plan.Measure))
	return err
}

// MergeSnapshots combines disjoint workers before calculating percentiles.
// Mixing paced and unpaced attempts leaves the pacing comparison undefined.
func MergeSnapshots(snapshots []LoadSnapshot) LoadSnapshot {
	merged := LoadSnapshot{
		Errors:   map[string]int{},
		Statuses: map[string]int{},
	}
	histogram := map[int]int{}
	unpaced := false

	for _, snapshot := range snapshots {
		merged.Bytes += snapshot.Bytes
		merged.Connections += snapshot.Connections
		merged.Failures += snapshot.Failures
		merged.Successes += snapshot.Successes
		merged.HTTPErrors += snapshot.HTTPErrors
		merged.TransportErrors += snapshot.TransportErrors
		merged.Fresh += snapshot.Fresh
		merged.Reused += snapshot.Reused
		merged.Requests += snapshot.Requests
		if p := snapshot.Pacing; p != nil {
			if merged.Pacing == nil {
				merged.Pacing = &Pacing{}
			}
			merged.Pacing.IdealStarts += p.IdealStarts
			merged.Pacing.MaxGapMs = max(merged.Pacing.MaxGapMs, p.MaxGapMs)
		} else if snapshot.Requests > 0 {
			unpaced = true
		}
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

	merged.Histogram = sortedHistogram(histogram)
	if unpaced {
		merged.Pacing = nil
	}
	return merged
}

// SummarizeSamples computes the same statistics for a batch of measured
// attempts as for a live run. The caller provides the measured wall time.
func SummarizeSamples(samples []Sample, measure MeasureMode, elapsed time.Duration) LoadSummary {
	recorder := newStatsRecorder()
	for _, sample := range samples {
		recorder.record(sample, measure)
	}
	return SummarizeSnapshot(recorder.snapshot(), elapsed)
}

// SummarizeSnapshot calculates rates using elapsed wall time and percentiles
// using only the successful responses in the histogram.
func SummarizeSnapshot(snapshot LoadSnapshot, elapsed time.Duration) LoadSummary {
	elapsedSeconds := elapsed.Seconds()
	averageUs := 0.0
	if snapshot.Successes > 0 {
		averageUs = float64(snapshot.TotalLatencyUs) / float64(snapshot.Successes)
	}

	return LoadSummary{
		Bytes:              snapshot.Bytes,
		BytesPerSecond:     safeRate(float64(snapshot.Bytes), elapsedSeconds),
		DurationMs:         float64(elapsed) / float64(time.Millisecond),
		Errors:             snapshot.Errors,
		Connections:        snapshot.Connections,
		Failures:           snapshot.Failures,
		HTTPErrors:         snapshot.HTTPErrors,
		TransportErrors:    snapshot.TransportErrors,
		Successes:          snapshot.Successes,
		Fresh:              snapshot.Fresh,
		Reused:             snapshot.Reused,
		Pacing:             snapshot.Pacing,
		SuccessesPerSecond: safeRate(float64(snapshot.Successes), elapsedSeconds),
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

// CompareSummaries calculates changes with the left run as baseline.
func CompareSummaries(left, right LoadSummary) CompareSummary {
	result := CompareSummary{
		Failures: FailureDelta{
			Delta: right.Failures - left.Failures,
			Left:  left.Failures,
			Right: right.Failures,
		},
		Throughput: delta(left.SuccessesPerSecond, right.SuccessesPerSecond),
	}
	if left.Successes > 0 && right.Successes > 0 {
		result.AverageLatency = delta(left.Latency.AverageMs, right.Latency.AverageMs)
		result.P95Latency = delta(left.Latency.P95Ms, right.Latency.P95Ms)
		result.P99Latency = delta(left.Latency.P99Ms, right.Latency.P99Ms)
	}
	return result
}

// FormatSummary reports latency only when at least one 2xx response completed.
func FormatSummary(summary LoadSummary) string {
	lines := []string{"Summary:"}
	if summary.Connections > 0 {
		lines = append(lines, fmt.Sprintf("  concurrency: %d", summary.Connections))
	}
	if p := summary.Pacing; p != nil {
		line := fmt.Sprintf("  pacing: %d of %d possible starts", summary.Requests, p.IdealStarts)
		if p.MaxGapMs > 0 {
			line += ", longest gap " + formatMs(p.MaxGapMs)
		}
		lines = append(lines, line)
	}
	lines = append(lines,
		fmt.Sprintf("  requests: %d (%.1f attempts/s)", summary.Requests, summary.RequestsPerSecond),
		fmt.Sprintf("  successful: %d (%d fresh, %d reused)", summary.Successes, summary.Fresh, summary.Reused),
		fmt.Sprintf("  failed: %d (%d HTTP, %d transport)", summary.Failures, summary.HTTPErrors, summary.TransportErrors),
		fmt.Sprintf("  duration: %s", formatMs(summary.DurationMs)),
		fmt.Sprintf("  throughput: %.1f successful req/s", summary.SuccessesPerSecond),
		fmt.Sprintf("  bandwidth: %s/s", formatBytes(float64(summary.BytesPerSecond))),
	)
	if summary.Successes == 0 {
		lines = append(lines, "  latency: unavailable (no completed 2xx responses)")
	} else {
		lines = append(lines,
			"  latency:",
			fmt.Sprintf("    average: %s", formatMs(summary.Latency.AverageMs)),
			fmt.Sprintf("    fastest: %s", formatMs(summary.Latency.FastestMs)),
			fmt.Sprintf("    slowest: %s", formatMs(summary.Latency.SlowestMs)),
			fmt.Sprintf("    p50: %s", formatMs(summary.Latency.P50Ms)),
			fmt.Sprintf("    p90: %s", formatMs(summary.Latency.P90Ms)),
			fmt.Sprintf("    p95: %s", formatMs(summary.Latency.P95Ms)),
			fmt.Sprintf("    p99: %s", formatMs(summary.Latency.P99Ms)),
			fmt.Sprintf("    p999: %s", formatMs(summary.Latency.P999Ms)),
		)
	}
	lines = append(lines, "  status codes:", formatCountMap(summary.Statuses), "  transport errors:", formatCountMap(summary.Errors))
	return strings.Join(lines, "\n")
}

// FormatCompare reports changes in successful throughput, latency and failures.
func FormatCompare(leftLabel string, left LoadSummary, rightLabel string, right LoadSummary, deltaSummary CompareSummary) string {
	lines := []string{
		"Compare:",
		fmt.Sprintf("  left: %s", leftLabel),
		indent(FormatSummary(left), 4),
		fmt.Sprintf("  right: %s", rightLabel),
		indent(FormatSummary(right), 4),
		"  delta (right vs left):",
		fmt.Sprintf("    throughput: %s", formatDelta(deltaSummary.Throughput, "successful req/s")),
	}
	if left.Successes == 0 || right.Successes == 0 {
		lines = append(lines, "    latency: unavailable")
	} else {
		lines = append(lines,
			fmt.Sprintf("    average latency: %s", formatDelta(deltaSummary.AverageLatency, "ms")),
			fmt.Sprintf("    p95 latency: %s", formatDelta(deltaSummary.P95Latency, "ms")),
			fmt.Sprintf("    p99 latency: %s", formatDelta(deltaSummary.P99Latency, "ms")),
		)
	}
	failures := deltaSummary.Failures
	lines = append(lines, fmt.Sprintf("    failures: %d -> %d (%+d)", failures.Left, failures.Right, failures.Delta))
	return strings.Join(lines, "\n")
}

// ParseMeasureMode validates a latency selection.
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

// Each worker owns a recorder. Sparse bins cost space only for observed
// latencies, with no fixed upper bound on the time they can represent.
type statsRecorder struct {
	totals    LoadSnapshot
	statuses  map[int]int
	histogram map[int]int
}

func newStatsRecorder() *statsRecorder {
	return &statsRecorder{
		totals:    LoadSnapshot{Errors: make(map[string]int)},
		statuses:  make(map[int]int),
		histogram: make(map[int]int),
	}
}

func (r *statsRecorder) record(sample Sample, measure MeasureMode) {
	s := &r.totals
	s.Requests++
	if sample.Status != 0 {
		r.statuses[sample.Status]++
	}
	if !sample.OK() {
		s.Failures++
		// A body read can fail after a status was received. Count the
		// status for diagnosis, but give the attempt a single outcome.
		if sample.Error != "" {
			s.TransportErrors++
			s.Errors[sample.Error]++
		} else {
			s.HTTPErrors++
		}
		return
	}

	s.Successes++
	if sample.Reused {
		s.Reused++
	} else {
		s.Fresh++
	}
	s.Bytes += sample.Bytes
	latency := sample.Total
	if measure == MeasureHeaders {
		latency = sample.FirstByte
	}
	us := latency.Microseconds()
	if us < 1 {
		us = 1
	}
	s.TotalLatencyUs += us
	if us < s.FastestUs || s.Successes == 1 {
		s.FastestUs = us
	}
	if us > s.SlowestUs {
		s.SlowestUs = us
	}
	r.histogram[int(us/latencyBucketUs)]++
}

func (r *statsRecorder) snapshot() LoadSnapshot {
	s := r.totals
	s.Statuses = make(map[string]int, len(r.statuses))
	for status, count := range r.statuses {
		s.Statuses[strconv.Itoa(status)] = count
	}
	s.Histogram = sortedHistogram(r.histogram)
	return s
}

func sortedHistogram(bins map[int]int) [][2]int {
	pairs := make([][2]int, 0, len(bins))
	for index, count := range bins {
		pairs = append(pairs, [2]int{index, count})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i][0] < pairs[j][0] })
	return pairs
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
	if snapshot.Successes == 0 {
		return 0
	}

	target := int(math.Ceil(float64(snapshot.Successes) * quantile))
	if target < 1 {
		target = 1
	}
	seen := 0
	for _, bucket := range snapshot.Histogram {
		seen += bucket[1]
		if seen >= target {
			// Keep the midpoint estimate within observed bounds, especially
			// for single samples and sub-millisecond responses.
			midpoint := float64(bucket[0]*latencyBucketUs + latencyBucketUs/2)
			return math.Max(float64(snapshot.FastestUs), math.Min(midpoint, float64(snapshot.SlowestUs)))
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
