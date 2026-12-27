## 2026-12-27 - Run the probe as the Machine's main process

### Session
- Partner: Edede Oiwoh

### Context
- The Fly example used an idle process to keep Machines alive for a later
  exec call. That made the portable image depend on a sleep utility.

### Decisions
- Package the existing static binary and HTTPS roots in a scratch image.
  Keep all orchestration in the Fly example. Check placement before launch,
  disable restarts and let Fly destroy the Machine when htp exits.
- Read the exit event and per-Machine logs after exit. Fly's log endpoint
  is internal and delivery can lag. Retry reads only. Reject incomplete
  batches so missing records cannot skew the timing summary.

### Changes
- Updated the Dockerfile, example controller, tests, readmes and packaging
  and measurement guides. The htp command and JSON Lines format are unchanged.
- Documented recovery for a controller interrupted before Machine launch.

### Verification
- Fly's remote build reported 3.0 MB. The first manual start returned HTTP
  412 during provisioning. Waiting for the stopped state fixed it.
- Verified exit 0 and all records on the single-region smoke test and on
  three HTTPS requests per region in all six regions. A separate run against
  a closed loopback port returned exit 2 with all 100 unique failure samples.
  Confirmed that Fly destroyed all test Machines and removed the temporary app.
- Go 1.26.12 passed module verification, race tests, vet and the six-region
  dry run. CLI help matched the previous binary. Delayed and duplicated logs,
  transient read failures and malformed provider data were tested locally.
