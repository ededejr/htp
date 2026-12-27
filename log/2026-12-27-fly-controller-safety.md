## 2026-12-27 - Guard Fly lifecycle replies

### Session
- Partner: Edede Oiwoh

### Context
- A malformed response can put provider data into reports or HTTP logs.
  A conflicting ID can point cleanup at a different Machine.

### Decisions
- Keep operation names, HTTP status and cancellation causes. Discard raw
  transport errors and suppress the executable's default HTTP logging.
- Pair the Machine ID with a random per-create name. When a create reply is
  lost or ambiguous, filter by a separate random metadata marker and
  verify the name and marker in the returned record. Never start a
  recovered Machine or retry creation.

### Changes
- Validate lifecycle fields at the Machines API boundary. Retain verified
  results and cleanup diagnostics after a failed acknowledgment or wait.
- Preserve cancellation when an incomplete response arrives at the same time.
  Retry missing names under the separate cleanup deadline, require a single
  match and check Fly's deletion acknowledgment. Keep manual recovery
  instructions for an interrupted process or failed lookup.

### Verification
- Local API and proxy fixtures reproduced reflected headers and trailers,
  a wrong deletion and a false destruction confirmation before the fix.
  The regression tests passed with the guard.
- A compiled controller logged unsolicited HTTP response bytes on stderr
  in three of three loopback runs before the change and zero of three after.
- The Fly race suite, 50 repetitions of both cancellation cases in
  TestRunCleanup, `go test -race -count=1 ./...`, `go vet ./...` and a
  six-region dry run passed. No live Machines were created.
- Reproduced the missing-ID cleanup gap and ran the recovery, lifecycle and
  provider error tests five times with the race detector. The fixture saw
  one deletion for the matching probe and none for ambiguous lists.
- Checked the documented Machines API filter and deletion response.
  A replacement with the same name and a different marker cannot authorize
  deletion. Preserve a definitive create rejection during cancellation.
- The create and list responses use the same identity check. A missing or
  contradictory marker on creation permits only a fresh lookup for cleanup.
