## 2026-12-27 - Protect credentials on redirects and proxy requests

### Session
- Partner: Edede Oiwoh

### Context
- A 307 could replay a POST over cleartext. Direct requests and tunneled
  requests could also carry credentials intended for a proxy.

### Decisions
- Refuse HTTPS downgrades at each hop. Preserve ordinary HTTP and HTTPS
  redirects, including method and body replay where appropriate.
- Bind explicit proxy credentials to the first selected HTTP(S) proxy.
  Leave proxy URL credentials to Go.

### Changes
- Route forward and CONNECT authentication in the HTTP transport.
- Use standard reason phrases in diagnostics. Omit cache headers and raw
  trailer errors on failed downloads and silence unsolicited HTTP logging
  in the CLI. Plain responses and library headers retain raw data.

### Verification
- Local fixtures reproduced the cleartext POST, origin header leak and
  reflected query before the change. The regressions passed after it.
- The strict HTTP/2 tunnel test checked the CONNECT and the origin separately.
  Forward proxy tests checked URL credential precedence and a proxy switch.
- Checked rejected opaque redirects, invalid proxy ports, malformed trailers
  and a CGI proxy configuration rejected before comparison.
- `go test -race -count=1 ./...` and `go vet ./...` passed locally.
