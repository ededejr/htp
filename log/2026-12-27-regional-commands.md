## 2026-12-27 - Run htp commands across regions

### Session
- Partner: Edede Oiwoh

### Context
- The Fly example could repeat a GET against one URL. Running a benchmark
  or comparing several pages required a separate workflow.

### Decisions
- Keep command parsing and measurement defaults in htp. Each region runs
  the complete command. Validate the plan before launching a Machine.
- Send command arguments and URL lists over the authenticated private
  connection. The worker accepts a single plan so retrying a lost reply
  cannot repeat a write.
- Pace lists sequentially and record redirects as responses. Preserve the
  original single-URL interface and its limits.

### Changes
- Added command preview and execution in `cmd`. The Fly controller accepts
  htp arguments after `--` or a same-origin list with `--urls`.
- Added private plan delivery and bounded command results to the worker
  and controller. The client shares connections across routes and uses a
  monotonic clock to order their samples.

### Verification
- `go test -race -count=1 ./...`, `go vet ./...` and `go mod verify` passed
  with Go 1.26.12. Built the CLI, controller and static Linux worker.
- Exercised direct requests, bench, loadtest and compare against local
  fixtures, including invalid writes, dropped replies and binary output.
- Verified that switching equivalent URL spellings cannot select an
  unsupported proxy. The regression failed before the fix.
- Checked a read-only URL list on disposable Machines. A timing check
  rejected one batch. A fresh pass with monotonic start times passed.
  Commands that change server state were tested on local fixtures only.
- Used a locally built scratch image after the remote builder stalled.
  Verified Machine removal and deleted the temporary app. The final
  proxy-selection fix was verified locally after the live launch.
