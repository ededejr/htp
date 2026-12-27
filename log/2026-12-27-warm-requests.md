## 2026-12-27 - Allocate less per request in load summaries

### Session
- Partner: Edede Oiwoh

### Context
- Even a summary-only run copied the URL and headers on every attempt and reserved space for DNS, connection and TLS timings on every hop.

### Decisions
- Share the template's URL and headers only when the request is untagged and no caller observes individual samples or responses. Give each attempt its own context and body reader.
- Keep a separate trace for each hop. A callback can still arrive after a request finishes.

### Changes
- In `lib/client.go`, allocate detailed trace state only when a caller needs the full trace.
- In `lib/loadtest_test.go`, check that concurrent POST requests retain their body and header through a 307 redirect and record a first-byte time and the final 204 status.

### Verification
- `go test -race -count=1 ./...`, `go vet ./...` and `go mod verify` passed.
- I ran five alternating pairs of `BenchmarkLoadSummary` with Go 1.26.12, `GOMAXPROCS=2` and `-benchtime=4000x -benchmem` against `649b730`. Median allocations fell from 87 to 84 per request and median allocated bytes from 7,229 to 6,391. The benchmark includes the local server. Timings varied across runs.
