## 2026-12-27 - Fix the Fly build path

### Session
- Partner: Edede Oiwoh

### Context
- The first live build after merging #1 passed configuration validation, then
  failed because flyctl looked for `examples/fly/Dockerfile`.

### Decisions
- Keep the repository root as the build context. Resolve the Dockerfile
  relative to the nested configuration file, as flyctl expects.

### Changes
- `examples/fly/fly.toml` points to `../../Dockerfile`. The command in the
  Fly example and the provider-independent image remain unchanged.

### Verification
- `go test -race -count=1 ./...`, `go vet ./...` and `go mod verify` passed.
- Ran the documented `fly deploy . --config examples/fly/fly.toml` command
  with a temporary app and the remote build-only and push flags. The build
  succeeded and produced the same image digest as the probe run.
- Verified three requests in one region, then five per region in all six
  regions with connection reuse and again with fresh connections. All
  returned HTTP 200. Fly listed no remaining Machines after each run.
