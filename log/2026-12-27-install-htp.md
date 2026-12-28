## 2026-12-27 - Install htp and read a trace

### Session
- Partner: Edede Oiwoh

### Context
- The README assumed a checkout. The first example described connection
  reuse without showing where it appears in a trace.

### Decisions
- Link to release binaries and use `@main` for a source install. Go resolved
  `@latest` to v1.1.0 because the module path has no `/v2` suffix.
- Show two lines from one run. Omit the proxy address and request IDs.

### Changes
- The README uses `htp` from PATH and identifies the examples that need a
  checkout.

### Verification
- Installed with `go install github.com/ededejr/htp@main` outside the repo.
  The first request opened a connection and the second reused it. Both
  opened new connections with `--fresh`.
- Checked the load and route examples against local servers, the Fly dry
  run and local links. `go test -race -count=1 ./...` and `go vet ./...`
  passed on Go 1.26.12.
