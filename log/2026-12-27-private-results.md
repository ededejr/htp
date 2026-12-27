## 2026-12-27 - Pull results over the Fly private network

### Session
- Partner: Edede Oiwoh

### Context
- The regional controller relied on an internal log endpoint. A missing log
  record meant losing the region even when the probe finished. The goal was
  direct retrieval without a public endpoint or an object store.

### Decisions
- Keep the ordinary htp binary and image unchanged. Use a separate scratch
  worker with the same Go HTTP client. Hold one batch in memory for up to
  45 seconds and retry interrupted downloads without rerunning the plan.
- Bind only to the Machine's 6PN address. Require a per-Machine token for
  reads and acknowledgments, even on a dedicated private network. Connect
  through fly proxy using a private local Unix socket.

### Changes
- Replaced Fly log collection with authenticated HTTP pull and validation
  before acknowledgment. Keep the verified batch if cleanup fails.
- Documented the worker image, private network and controller prerequisites.
  Local and remote runs share a 2 MiB encoded batch limit per region.

### Verification
- Go 1.26.12 passed `go mod verify`, `go test -race -count=1 ./...` and
  `go vet ./...`. Checked help, the six-region dry run and local documentation links.
- Tested interrupted reads, invalid data, failed acknowledgment, expiry,
  oversized results, private addressing and cleanup with local fixtures.
- Fly's remote builder reported 3.0 MB. With flyctl 0.4.59 on macOS, I
  verified a running probe had a private IPv6 address and zero services.
  The temporary app had no public IPs. Two requests in each of six regions
  returned HTTP 200. A closed loopback port produced 100 distinct failed
  attempts and exit 2. Verified no Machines remained and deleted the app.
