## 2026-12-27 - Guard Fly lifecycle replies

### Session
- Partner: Edede Oiwoh

### Context
- A malformed response can put provider data into reports or HTTP logs.
  A conflicting ID can point cleanup at a different Machine.

### Decisions
- Keep operation names, HTTP status and cancellation causes. Discard raw
  transport errors and suppress the executable's default HTTP logging.
- Require a unique Machine ID for launch and deletion. Keep cleanup available
  for a known ID when placement or state is ambiguous.

### Changes
- Validate lifecycle fields at the Machines API boundary. Retain verified
  results and cleanup diagnostics after a failed acknowledgment or wait.
- Preserve cancellation when an incomplete response arrives at the same time.
  Document how to check for a leftover Machine.

### Verification
- Local API and proxy fixtures reproduced reflected headers and trailers,
  a wrong deletion and a false destruction confirmation before the fix.
  The regression tests passed with the guard.
- A compiled controller logged unsolicited HTTP response bytes on stderr
  in three of three loopback runs before the change and zero of three after.
- The Fly race suite, 50 repetitions of both cancellation cases in
  TestRunCleanup, `go test -race -count=1 ./...`, `go vet ./...` and a
  six-region dry run passed. No live Machines were created.
