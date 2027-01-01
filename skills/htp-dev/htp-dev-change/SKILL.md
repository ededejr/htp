---
name: htp-dev-change
description: Take an underspecified htp change from a reproducible symptom through implementation and verification. Use for new CLI flags, output, help, docs and changes spanning commands.
metadata:
  internal: "true"
---

# Change htp

Read the [principles](../references/principles.md) and the relevant section
of [readme.md](../../../readme.md). Start with the smallest invocation that
expresses the request. For unclear bugs, capture the expected output, stream
and exit status before choosing a file.

1. Follow [newRootCommand](../../../cmd/root.go) to the affected command.
   Keep options on a fresh command instance so tests and repeated invocations
   cannot inherit old flags.
2. Put shared request flags in [addRequestFlags](../../../cmd/request_root.go).
   Follow the value through `buildRequestConfig` to `lib.RequestOptions`.
   For load commands check [loadCmdFlags.plan](../../../cmd/load_common.go)
   and the recorded settings. Exclude headers, payloads and targets from settings.
3. Preserve the flag split. Direct `-d` means data, while load commands use
   it for duration. Use `--data` for bodies across modes. Direct count and
   duration are mutually exclusive. Load plans allow both.
4. Assert behavior through [invoke](../../../cmd/integration_test.go) with
   a local server. Check stdout, stderr and returned error independently.
   Cover parsing in [request_root_test.go](../../../cmd/request_root_test.go).
   Update help and the example that a user would copy.

Run the relevant help command and the CLI suite.

```sh
go run . --help
go run . bench --help
go test -count=1 ./cmd
```

Use [Trace HTTP](../htp-dev-trace/SKILL.md) for a change to one observation,
[Benchmark HTTP](../htp-dev-benchmark/SKILL.md) for load behavior, and
[Measure regions](../htp-dev-regions/SKILL.md) if shared request options
or the JSON Lines sample schema change.
