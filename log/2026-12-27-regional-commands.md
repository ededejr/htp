## 2026-12-27 - Run htp commands across regions

### Session
- Partner: Edede Oiwoh

### Context
- The Fly example could repeat a GET against one URL. Running a benchmark
  or comparing two targets required a separate workflow.

### Decisions
- Keep command parsing and measurement defaults in htp. Each region runs
  the complete command. Validate the plan before launching a Machine.
- Send command arguments over the authenticated private
  connection. The worker accepts a single plan so retrying a lost reply
  cannot repeat a write.
- Preserve the original single-URL interface and its limits.

### Changes
- Added command preview and execution in `cmd`. The Fly controller accepts
  htp arguments after `--`.
- Added private plan delivery and bounded command results to the worker
  and controller.

### Verification
- `go test -race -count=1 ./...`, `go vet ./...` and `go mod verify` passed
  with Go 1.26.12. Built the CLI, controller and static Linux worker.
- Exercised direct requests, bench, loadtest and compare against local
  fixtures, including invalid writes, dropped replies and binary output.
