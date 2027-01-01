---
name: htp-dev-benchmark
description: Change or diagnose htp bench, loadtest or compare scheduling, warm-ups, rate limits, histograms, throughput and comparison deltas.
metadata:
  internal: "true"
---

# Benchmark HTTP

Read the [principles](../references/principles.md) and the plan defaults in
[load_common.go](../../../cmd/load_common.go). [bench](../../../cmd/bench.go)
and [loadtest](../../../cmd/loadtest.go) share a constructor. Check both the
measurement mode and the request budget. Overriding one need not change the other.

- **Too many requests or wrong duration.** Follow `RunLoadTestContext` and
  `runPhase` in [loadtest.go](../../../lib/loadtest.go). Workers share one
  timer that restarts when a worker takes a slot. Slow responses must never
  accumulate starts. Warm-ups share the pool but their samples and the pacing
  gap stay outside measured time. The earlier limit stops new starts.
  In-flight work drains under individual timeouts. Parent cancellation
  interrupts waiting workers and requests already in flight.
- **Unexpected throughput or percentiles.** Inspect the worker-local
  `statsRecorder.record` and `MergeSnapshots`. Merge bucket counts before
  ranking. Keep the 100 µs midpoint estimate within observed extrema. The
  recorder benchmark isolates bookkeeping and excludes network latency.
- **Surprising deltas.** [compare.go](../../../cmd/compare.go) alternates
  starting sides (A, B, B, A for two rounds). Each run gets a new pool.
  Sum elapsed time per side, keep sequential concurrency unchanged and
  calculate right minus left using successful throughput. Emit a null
  delta if either side has no successes. Warm-ups and rounds repeat writes.

Use [scheduler and summary tests](../../../lib/loadtest_test.go) and
[CLI integration tests](../../../cmd/integration_test.go).

```sh
go test -race -count=1 ./lib -run '^Test(RunLoad|Load|AutomaticLoad|Summarize)'
go test -count=1 ./cmd -run '^Test(CommandsApply|Compare|RejectInvalidLoad)'
go test ./lib -run '^$' -bench '^BenchmarkSingleWorkerRecorder$' -benchmem
```

For bad input samples, follow [Trace HTTP](../htp-dev-trace/SKILL.md).
Changes to `SummarizeSamples` also affect [regional reports](../htp-dev-regions/SKILL.md).
