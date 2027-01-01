---
name: htp-dev-regions
description: Plan or interpret multi-region htp runs and change the standalone Fly controller, including Machine placement, partial reports, cancellation and cleanup.
metadata:
  internal: "true"
---

# Measure regions

Read the [principles](../references/principles.md) and the
[Fly runbook](../../../examples/fly/README.md). Use the separate
[controller](../../../examples/fly/main.go) for geographic placement.
A normal container measures from its own host.

## Choose the mode

- `--dry-run` validates and prints a plan without calling the provider or
  target. `all` is a fixed list in [Regions](../../../examples/fly/internal/probe/probe.go).
  Check the codes, method and total workload before running. A command
  after `--` runs in full per region, including warmup and both comparison sides.
- `--local` runs the requested operation on this computer via `Plan.Measure`. It bypasses
  the worker image, private proxy and Machines API.
- For an authorized live run, follow the runbook with a dedicated app,
  trusted image and short-lived token. Machines inherit app secrets. Use a
  public URL without tokens. Start with one region and confirm cleanup before
  expanding. Investigate failed cleanup before launching more jobs.

## Follow one result

1. `Plan.Run` passes a bounded plan to the Fly client, which sends it
   as JSON in `HTP_PLAN` only for the original single-URL form. Use the
   authenticated `PUT /plan` for commands and URL lists. The worker sends
   the list to `htp routes -` on stdin. A repeated upload
   must never rerun a command. The worker runs `htp` from `PATH`
   via `Plan.Exec`. Local runs use `Plan.MeasureJSON` in process. Both paths
   share the command arguments and the 2 MiB batch limit.
2. The [Fly client](../../../examples/fly/internal/fly/client.go) checks
   placement and opens a [private proxy](../../../examples/fly/internal/fly/proxy.go)
   before launch. Keep the local Unix socket private. The
   [worker](../../../examples/fly/worker/main.go) binds only to its Fly
   private IPv6 address. Authenticate uploads, reads and acknowledgments
   with a separate random token per Machine. Never print the token.
3. The [controller](../../../examples/fly/internal/fly/pull.go) retries
   interrupted reads without repeating the probe. `Plan.Decode` validates
   the command output or batch before acknowledgment. Check each route
   against the shuffled order and reject unexplained partial batches. Keep verified
   samples on acknowledgment or cleanup errors. Preserve the worker’s
   45-second expiry and the controller’s separate cleanup deadline.
4. Compare new and reused connections separately. Report sample counts,
   failed attempts and proxy use. The Cloudflare Ray location describes
   the responding edge. Attribute the probe to the verified Machine region.

If a report appears missing, capture stdout even on a nonzero exit. The
controller’s `--json` wraps results in one document. For commands after
`--`, read `command.exitCode` and decode the base64 output streams. Check
`results[i].error` for a rejected batch or provider failure, then inspect
`samples`. When every attempt times out, a valid report still contains
the failed samples and both `new` and `reused` are null.

## Verify without provisioning

```sh
go test -race -count=1 ./examples/fly/...
go run ./examples/fly https://example.invalid/ --regions all --dry-run
```

[Integration tests](../../../examples/fly/main_test.go) run the compiled CLI
against a local server. Use the [API tests](../../../examples/fly/internal/fly/client_test.go)
for lifecycle failures and [probe tests](../../../examples/fly/internal/probe/probe_test.go)
for malformed output. Follow [Package htp](../htp-dev-package/SKILL.md) for image
startup or [Trace HTTP](../htp-dev-trace/SKILL.md) for per-request data.
