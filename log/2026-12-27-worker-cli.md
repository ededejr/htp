## 2026-12-27 - Run the installed htp command on Fly

### Session
- Partner: Edede Oiwoh

### Context
- A worker could send requests even when the CLI was missing. I want the
  same executable to handle measurements in each region.

### Decisions
- Build htp and the worker together. Keep the CLI image independent.
- Keep local runs self-contained. Use the same arguments and output limits
  for in-process runs and child processes.

### Changes
- The worker invokes htp through PATH without a shell. It cancels the child
  on timeout or overflow and keeps reports that exit 2.
- HTP_MAX_OUTPUT_BYTES bounds both streams. The CLI checks large fields
  before encoding each sample and exits 3 on overflow.
- The CLI now reads route lists from files or stdin. The controller sends
  the list privately and the worker feeds it to `htp routes -`.
- Check the encoded environment entry for a single URL before launch.

### Verification
- A missing-PATH regression sent requests before the fix and none after it.
- I checked direct requests, bench, loadtest, compare and cancellation
  with the compiled CLI and local servers.
- I checked the shuffled order, stopping at HTTP 429, and interrupting
  a command that was waiting for stdin. I also checked the encoded size
  when the second region’s seed adds a digit.
- The race suite, vet and module verification passed. Both Linux binaries
  cross-compiled. The container build was blocked before startup.
