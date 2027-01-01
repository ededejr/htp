# Measurement principles

## One attempt can span several network requests

Use [Client.Do](../../../lib/client.go) for each attempt. Redirects and
transport retries can add requests. First byte and total start at the original
attempt. Connection phases, peer and reuse describe the final hop. An absent
phase was unobserved. A proxy can be the peer.

Both measurement modes drain the body. `headers` selects the first byte for
latency and `body` selects completion. Body bytes count data delivered after
any transparent decompression. A connection marked fresh can still hit
warm DNS or CDN caches.

## Classify once, aggregate later

[Sample.OK](../../../lib/client.go) defines success. Keep status counts for
diagnosis even when reading the body fails.

| Final observation | Outcome | Contributes latency and bytes to the summary |
| --- | --- | --- |
| Complete 2xx | Success | Yes |
| Complete 503 | HTTP failure | No |
| Truncated 200 | Transport failure with status 200 | No |

Keep failed attempts in the sample stream. [Summaries](../../../lib/loadtest.go)
divide attempts and successes separately by elapsed wall time. With no
successes, JSON latency is null. Missing data must never look like a fast run.

## Preserve the interface between processes

- Direct `--json` writes one sample per line with durations in nanoseconds.
  Load commands emit one JSON document with latency in milliseconds.
  Keep diagnostics on stderr. Preserve zero-valued fields that consumers
  distinguish from missing data.
- The [CLI](../../../cmd/root.go) exits 0 on success, 1 for setup or execution
  errors, 2 for a report with failures or no successes, 3 when the optional output
  cap is exceeded, and 130 on cancellation.
  Read usable stdout even on exit 2. Check exit codes with the compiled binary
  because `go run` wraps a nonzero exit.
- Use local fixtures for validation. Live probes require an authorized target
  and a bounded workload. Successful URLs may include query strings. Keep
  private URLs and credentials out of examples, fixtures and public logs.
