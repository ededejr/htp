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

### Changes
- [PR #1](https://github.com/ededejr/htp/pull/1) adds JSON Lines for direct
  requests, separates failed attempts from successful timings, and adds
  pacing, warm-ups, alternating comparisons and a portable container build.
- [AGENTS.md](../AGENTS.md) defines commit and session conventions.
  The [router](../skills/htp/SKILL.md) directs changes, HTTP tracing,
  benchmark analysis, packaging and regional measurements. The Git ignore
  exception makes that directory visible while leaving binaries ignored.
- Restored the original level-three `htp` title in [readme.md](../readme.md).

### Verification
- `go test -race ./...`, `go vet ./...` and the focused workflow tests
  passed. The recorder benchmark ran, and both the native CLI and static
  Linux amd64 build succeeded.
- `go run ./examples/fly https://example.invalid/ --regions all --dry-run`
  printed six regions and 30 planned GETs. A local two-timeout check
  preserved both samples and returned null latency groups.
- The skill validator accepted the router and all five workflows. Local
  Markdown links and staged files were checked in a clean export.
- `head -n 1 readme.md` printed `### htp`. The remaining README text
  matched the previous revision.
- The Docker daemon was unavailable. The image and live Fly run remain
  unverified. The preview did not provision resources.
