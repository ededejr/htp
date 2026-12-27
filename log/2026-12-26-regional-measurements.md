## 2026-12-26 - Portable HTTP measurements and repository guidance

### Session
- Partner: Edede Oiwoh

### Context
- Prepare htp for measuring edede.com from multiple regions and make the
  workflow easy to follow in future Codex sessions.

### Decisions
- Share one HTTP client across commands. Keep regional orchestration in a
  separate Fly example so other providers can run the same image.
- Use one root instruction file and a router with five workflows. Keep
  shared measurement rules in one reference and operational steps in the
  existing READMEs.
- Validate both comparison targets before either can send a request.
  Distinguish omitted limits from explicit zero. Pace the worker pool from
  each admitted start so missed slots cannot trigger a burst.

### Changes
- [PR #1](https://github.com/ededejr/htp/pull/1) adds JSON Lines for direct
  requests, separates failed attempts from successful timings, and adds
  pacing, warm-ups, alternating comparisons and a portable container build.
- [AGENTS.md](../AGENTS.md) defines commit and session conventions.
  The [router](../skills/htp/SKILL.md) directs changes, HTTP tracing,
  benchmark analysis, packaging and regional measurements. The Git ignore
  exception makes that directory visible while leaving binaries ignored.
- Restored the original level-three `htp` title in [readme.md](../readme.md).
- Fixed malformed redirect diagnostics, immediate close on HTTP 101 and
  strict HTTP/2 through an HTTPS proxy in `lib/client.go`. The proxy and
  target use separate TLS handshakes. The target must still negotiate h2.
- Added regression tests for these cases, CLI validation and slow warm-ups.
  Examples save captures under the ignored `dist/` directory.

### Verification
- `go test -race ./...`, `go vet ./...` and the focused workflow tests
  passed. The recorder benchmark ran, and both the native CLI and static
  Linux amd64 build succeeded.
- `go run ./examples/fly https://example.invalid/ --regions all --dry-run`
  printed six regions and 30 planned GETs. A local two-timeout check
  preserved both samples and returned null latency groups.
- The skill validator accepted the router and all five workflows. Local
  Markdown links and staged files were checked in a clean export.
- `head -n 1 readme.md` printed `### htp`. The invalid comparison sent
  zero writes to a local server, down from three. After a slow warm-up at
  five starts per second, measured starts were about 200 ms apart.
- `go test -race -shuffle=on -count=5 ./...` passed with Go 1.27.5.
  Two shuffled runs passed on Go 1.26.12. Both versions passed `go vet ./...`.
  Static Linux builds succeeded for amd64 and arm64.
- The Docker daemon was unavailable. The image and live Fly run remain
  unverified. The preview did not provision resources.
