## 2026-12-27 - Preserve private result errors

### Session
- Partner: Edede Oiwoh

### Context
- The worker exited before serving an oversized batch, so the controller
  retried an unavailable endpoint. A canceled proxy could also report an
  unexpected exit when both events reached the controller together.

### Decisions
- Return HTTP 413 through the authenticated endpoint without partial data.
  Preserve cancellation when the proxy exits during setup or delivery.
- Report interrupted reads and keep raw acknowledgment errors private.
  The HTTP client may quote a malformed redirect header.

### Changes
- Shared the size error between local and remote runs. Exercised the
  production redirect guard and retained validated samples on failed
  acknowledgment and cancellation during cleanup.
- Wait for the worker listener to close on early cancellation. Corrected
  the regional workflow guides and checked connection and gzip options.

### Verification
- Reproduced the worker timeout, lost cancellation cause, open listener
  and echoed redirect header locally. Both cancellation regressions passed
  30 times under the race detector. A temporary loopback integration check
  passed complete and oversized batches between the worker and collector.
- Go 1.26.12 passed the full race suite and vet. The earlier Fly run
  covered the preceding revision.
- A local HTTP fixture with large headers confirmed that the compiled
  controller exits 1 and emits no report for an oversized local batch.
