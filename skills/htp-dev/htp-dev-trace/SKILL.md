---
name: htp-dev-trace
description: Investigate or change a single htp request, redirect, connection reuse, TLS negotiation, response streaming, timeout or trace sample.
metadata:
  internal: "true"
---

# Trace HTTP

Read the [principles](../references/principles.md), then follow
[runRequestConfig](../../../cmd/request_root.go) into
[NewClient and Client.Do](../../../lib/client.go).

1. Separate formatting from measurement. A plain request streams the body,
   HEAD prints headers, and repeated, traced or JSON requests drain without
   printing bodies. Keep output write errors distinct from download failures.
2. Test transport changes in [client_test.go](../../../lib/client_test.go)
   with a local server. Share the transport across normal attempts. Clone
   the request and replay its body for each attempt. Keep sequence tagging
   opt-in because it changes cache keys.
3. For `--fresh`, isolate the transport per attempt. Disabling keep-alives
   alone can still allow concurrent HTTP/2 streams to share a connection.
   Strict `h2` must reject fallback before sending a write.
4. For timing bugs, inspect `hopTrace`. Callbacks can overlap or arrive late.
   Match parallel dials by address, snapshot under the lock and discard
   speculative connection phases on reuse. Keep a distinct trace per redirect.
5. Preserve status and partial bytes on a body timeout. Test redaction on
   failing redirects, including credentials embedded in a Location value.

```sh
go test -race -count=1 ./lib -run '^TestClient'
go test -count=1 ./cmd -run '^TestRequestAndRepeatedTrace$'
```

Follow [Benchmark HTTP](../htp-dev-benchmark/SKILL.md) if a sample changes
classification. Check [Measure regions](../htp-dev-regions/SKILL.md) when
changing serialized fields or timing units.
