## 2026-12-27 - Validate requests before sending writes

### Session
- Partner: Edede Oiwoh

### Context
- With port 65536 on the right, a two-round comparison still sent six
  POSTs to the left. The report also printed query strings and fragments.

### Decisions
- Check the request template before any warm-up. Keep the query on the
  request and identify each side by position if the labels match.

### Changes
- The client checks the destination, query spaces, header fields, Host,
  User-Agent and body framing. Regional previews use the same URL checks.
- Text and JSON comparison labels omit user information, queries and fragments.

### Verification
- The invalid comparison sent zero POSTs to the local fixture after the
  fix. Both the comparison and Fly preview exited 1 on the invalid port.
- `go test -race -count=1 ./...` and `go vet ./...` passed on Go 1.27.5.
  `go test -count=1 ./lib ./cmd ./examples/fly` passed on Go 1.26.12.
- Checked help, local documentation links and a dry run with a valid
  leading-zero port. No live provider calls.
