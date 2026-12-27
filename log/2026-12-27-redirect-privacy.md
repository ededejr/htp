## 2026-12-27 - Protect credentials on redirects and proxy requests

### Session
- Partner: Edede Oiwoh

### Context
- A 307 could replay a POST over cleartext. Direct requests and tunneled
  requests could also carry credentials intended for a proxy.

### Decisions
- Refuse HTTPS downgrades at each hop. Preserve same-origin body replay
  and Host overrides. After a change of origin allow only bodyless GET or
  HEAD and discard caller headers and Referer for the rest of the chain.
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
- A two-port fixture reproduced body and header leaks on cross-origin
  redirects. Verified rejection before replay and two clean reads after
  a 303. An unsupported SOCKS4 proxy received plaintext before validation.
  The regression now rejects it on setup and on redirects.
- Confirmed an absolute 307 preserves the body and virtual Host when
  the two port strings differ only by leading zeroes.
- Applied the same origin check to proxy credentials. Distinct Unicode DNS
  names and case-sensitive IPv6 zones must not share CONNECT credentials.
  Expanded and compressed forms of one IPv6 address share an origin.
- Verified that an IPv6 redirect keeps explicit authorization and cookies
  when Go would otherwise drop them on the change of spelling.
- A CGI proxy configuration blocked a remote HTTP dry run. Kept local
  proxy preflight in client creation and comparison, leaving remote template
  validation independent of the controller's environment.
- `go test -race -count=1 ./...` and `go vet ./...` passed locally.
