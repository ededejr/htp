## 2026-12-27 - Skip encoding oversized regional results

### Session
- Partner: Edede Oiwoh

### Context
- The JSON encoder buffers a whole sample. Escaping a large response header
  could exhaust worker memory before the 2 MiB limit was checked.

### Decisions
- Check a lower bound from the URL, cache headers and error detail before
  encoding. Keep the exact encoded length check for escaping and formatting.

### Changes
- Updated Plan.MeasureJSON, which serves both local and private worker runs.
  Added coverage for headers that fit or exceed the limit after escaping.

### Verification
- The compiled local controller read a loopback response with a 9 MiB
  CF-Ray value of ampersands. Across six runs per version with both orders,
  median peak RSS fell from about 221 MiB (189–250) to 40 MiB (39–46)
  on Go 1.27.5, macOS arm64. Each process made one request, exited 1 with
  the size diagnostic and wrote no report. This measures rejection only.
- Size and private worker tests passed three times under the race detector,
  including HTTP 413. `go test -race -count=1 ./...`, `go vet ./...` and
  the six-region dry run passed. No live Fly traffic.
