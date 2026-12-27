## 2026-12-27 - Measure connection use, completion and pace

### Session
- Partner: Edede Oiwoh

### Context
- A speculative dial could appear reused before its first request. Buffered
  output could finish after the deadline and still count as a success.
  Delayed worker startup could admit two attempts together.

### Decisions
- Count first acquisition per socket. Omit setup times when another attempt
  owns the dial or the transport retries. The separate strict HTTP/2 dialer
  for HTTPS proxies retains Go's reuse flag and omits setup times.
- Keep the rate limit on worker admissions. Network arrival times can vary.
  A long gap or too few starts can reveal a stall outside the latency sample.

### Changes
- In lib/client.go, check the deadline at the same instant used for total
  duration. Keep earlier errors, status and bytes. A blocked output writer
  must still return before the client can report its result.
- In lib/loadtest.go, pace the first start, assign sequence numbers on
  admission and report possible starts and the longest gap. Comparisons
  combine runs without counting the pause between them.
- Updated the CLI help and readme and added client, scheduler and CLI tests.
- Mark the selected proxy route even on setup failure. Omit ambiguous
  timings when a strict HTTP/2 tunnel fails before acquiring a connection.

### Verification
- Reproduced all three failures on the original implementation. The focused
  tests now distinguish a new pooled socket, reject the late gzip write and
  space two delayed starts 100 ms apart at 10 attempts per second.
- A virtual 450 ms run with a blocked worker recorded two starts out of five
  and a 350 ms gap. A separate test simulated HTTP/2 dial ownership.
- `go test -race -count=1 ./...` and `go vet ./...` passed on Go 1.26.12 and
  1.27.5. Checked direct and bench help. All servers were local.
- Reproduced the misleading tunnel timings on failed negotiation. The
  strict proxy regression passed five runs with the race detector.
