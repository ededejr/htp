---
name: htp
description: Choose the htp workflow for a change, diagnosis, build or regional measurement. Start here when the affected command or layer is unclear.
---

# Route an htp task

Start with [AGENTS.md](../../AGENTS.md) and the [shared principles](references/principles.md).
Pick the row that explains the observed problem. Read a second guide only
when the change crosses its boundary.

| Request or symptom | Start here |
| --- | --- |
| “Fix this”, a new flag, CLI output, docs, or unclear ownership | [Change htp](change-htp/SKILL.md) |
| One request has surprising timing, protocol, reuse, bytes or status | [Trace HTTP](trace-http/SKILL.md) |
| Samples look right but throughput, percentiles, rate or comparisons look wrong | [Benchmark HTTP](benchmark-http/SKILL.md) |
| Build the CLI, change Go, ship an archive or debug the image | [Package htp](package-htp/SKILL.md) |
| Compare locations, diagnose a missing region or change the Fly runner | [Measure regions](measure-regions/SKILL.md) |

If “slow” is ambiguous, first identify the command and one observed result.
Trace a single attempt before tuning the worker pool. If only the container
fails, check its entrypoint before investigating regional placement. For a
vague implementation request, default to **Change htp**.

## Required before push

- Review the scoped diff and `git status --short`. Check new files with
  `git diff --cached --check` after staging. Exclude builds, captures and secrets.
- For Go changes, format touched files, run the focused checks, then
  `go test -race ./...` and `go vet ./...`. For docs, resolve local links
  and exercise affected examples safely. Report any unavailable check.
- Check the affected help, documentation and consumers when a public
  interface changes. Record the session per [AGENTS.md](../../AGENTS.md).
  Keep local checks separate from publishing or launching a live job.
