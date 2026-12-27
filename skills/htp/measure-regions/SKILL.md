---
name: measure-regions
description: Plan or interpret multi-region htp runs and change the standalone Fly controller, including Machine placement, partial reports, cancellation and cleanup.
---

# Measure regions

Read the [principles](../references/principles.md) and the
[Fly runbook](../../../examples/fly/README.md). Use the separate
[controller](../../../examples/fly/main.go) for geographic placement.
A normal container measures from its own host.

## Choose the mode

- `--dry-run` validates and prints a plan without calling the provider or
  target. `all` is a fixed list in [Regions](../../../examples/fly/internal/probe/probe.go).
  Check the codes and total GET budget before running.
- `--local` makes real GETs on this computer via `Plan.Measure`. It bypasses
  the image, remote CLI parser and Machines API.
- For an authorized live run, follow the runbook with a dedicated app,
  trusted image and short-lived token. Machines inherit app secrets. Use a
  public URL without tokens. Start with one region and confirm cleanup before
  expanding. Investigate failed cleanup before launching more jobs.

## Follow one result

1. `Plan.Run` constructs an argument vector for the ordinary CLI. Keep
   requests sequential within each region and bound cross-region parallelism.
   Fit per-request timeouts and pauses inside the plan budget.
2. The [Fly client](../../../examples/fly/internal/fly/client.go) checks
   placement before starting the command as the main process. Check the
   exit event and [per-Machine logs](../../../examples/fly/internal/fly/logs.go)
   after auto-destruction. Retry delayed reads without replaying the probe.
   Preserve the separate cleanup deadline on cancellation.
3. `decodeBatch` requires exactly one valid JSON line per attempt, including
   `status`, `bytes` and `reused` even when zero or false. Keep complete
   batches on exit 2 or a separate cleanup error. Report placement failures
   per region. Derive elapsed time from the first start to the last completion.
4. Compare new and reused connections separately. Report sample counts,
   failed attempts and proxy use. The Cloudflare Ray location describes
   the responding edge. Attribute the probe to the verified Machine region.

If a report appears missing, capture stdout even on a nonzero exit. The
controller turns per-request JSON Lines into one JSON document. Check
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
for malformed output. Follow [Package htp](../package-htp/SKILL.md) for image
startup or [Trace HTTP](../trace-http/SKILL.md) for per-request data.
