## 2026-12-27 - Skip unused trace fields in load summaries

### Session
- Partner: Edede Oiwoh

### Context
- Aggregate runs built full per-request diagnostics that nobody read.

### Decisions
- Keep a single HTTP client and body drain. Record connection use and
  first byte on every hop. Keep full details for direct calls, verbose
  output and callbacks. Classify failures the same way in both modes.

### Changes
- The load plan selects reduced tracing for runs without observers.
  The client skips phase and peer collection and URL formatting for
  successful summary samples.

### Verification
- Tests compared observed and unobserved runs with a redirect, a 503
  and a truncated 200. The race suite and vet passed on Go 1.27.5.
- Five pairs of 4,000 warm loopback GETs with one worker and GOMAXPROCS=2
  on macOS arm64 used 105 allocations per request before and 87 after.
  The benchmark includes both client and fixture. Wall times varied widely.
  This test established an allocation reduction only.
