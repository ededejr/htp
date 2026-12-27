# Run htp on Fly Machines

Run these commands from the repository root. The [Dockerfile](../../Dockerfile)
builds the ordinary htp CLI. Use the Fly CLI for a single job or the optional
Go program in this directory for a combined report.

## Preview the regional run

```sh
go run ./examples/fly https://edede.com/ --regions all --dry-run
```

The dry run contacts neither Fly nor the target. With the default settings,
the plan covers six locations, five GETs per location and a 250 ms pause
between GETs. Each request has a five-second timeout.

To check the report format on this computer, run the following command. It
makes three real requests from here without creating a Machine.

```sh
go run ./examples/fly https://edede.com/ --local --fresh -n 3 --json
```

## Prepare Fly once

Use a dedicated app with no secrets and a trusted image built from this checkout.
Machines inherit the app's secrets. Fly stores the command and the JSON
output in logs, including URLs and response metadata. Use public URLs
without credentials or sensitive query parameters. The regional runner
only sends GETs.
The build and Machines may incur [Fly charges](https://docs.fly.io/about/pricing).

After signing in with `fly auth login`, choose a unique app name. Build and
push the probe image without deploying a persistent service.

```sh
export HTP_FLY_APP="your-unique-probe-app"
fly apps create "$HTP_FLY_APP"
export HTP_FLY_IMAGE="registry.fly.io/$HTP_FLY_APP:probe-v1"
fly deploy . --config examples/fly/fly.toml --app "$HTP_FLY_APP" --remote-only --build-only --push --image-label probe-v1
```

Alternatively, replace the last command with a local Docker build and push.

```sh
fly auth docker
docker buildx build --pull --platform linux/amd64 --push -t "$HTP_FLY_IMAGE" .
```

Use a new image label for updated builds. Republish the image if Fly removes
an unused tag.

## Run a single Fly job

With the image pushed, choose a region and pass htp arguments after `--`.
The CLI prints the Machine ID. Use it to read probe output from Fly logs.

```sh
fly machine run -a "$HTP_FLY_APP" -r iad --rm "$HTP_FLY_IMAGE" -- https://edede.com/ --count 5 --interval 1s --json
fly logs -a "$HTP_FLY_APP" --machine MACHINE_ID --no-tail
```

## Run the regional controller

The controller reports median time to first byte and full download time for
successful responses, grouped by new and reused connections. `--json` keeps
each sample, including failures, HTTP version, IP family, cache status and
Cloudflare Ray ID when available. Startup and teardown time are excluded.

Use a short-lived, app-scoped token. Start with one region and check cleanup
before expanding.

```sh
export FLY_API_TOKEN="$(fly tokens create deploy -a "$HTP_FLY_APP" --expiry 1h)"
go run ./examples/fly https://edede.com/ --regions iad -n 3
fly machine list -a "$HTP_FLY_APP"
mkdir -p dist
go run ./examples/fly https://edede.com/ --regions all --parallel 3 --compression --json > dist/regions.json
fly machine list -a "$HTP_FLY_APP"
unset FLY_API_TOKEN
```

Use the current controller with the `scratch` image. Older controllers
expect a sleep utility that the image no longer includes.

The controller uses the [Machines API](https://docs.fly.io/machines/api/machines-resource)
to create a stopped Machine and check its region. It starts the ordinary
`/htp URL --count N --json` command once. Fly removes the Machine when
htp exits. No shell, public service or persistent volume is needed.

After exit, the controller checks the exit event and reads the Machine's
[Fly logs](https://docs.fly.io/monitoring/logs-api-options). Fly treats this
log endpoint as internal. Delivery can lag or lose entries. The controller
retries reads for up to 15 seconds without repeating GETs to the target.
It accepts complete batches on exit 0 or 2. Missing or malformed samples
produce a regional error and no timing summary for that region.

On cancellation the controller requests forced deletion. If it loses the
creation response or stops before launch, a stopped Machine can remain.
Check `fly machine list -a "$HTP_FLY_APP"` after an interrupted run. Remove
any leftover probe with `fly machine destroy MACHINE_ID --force -a "$HTP_FLY_APP"`.

`all` is a fixed list of six [Fly regions](https://docs.fly.io/reference/regions)
(`sjc,iad,lhr,fra,sin,nrt`). Use `--regions iad,fra,nrt` or other explicit
codes to match the locations available to your account. By default, the
controller runs up to three Machines at once. Each run allows up to 32 regions
and 100 requests per region. Timeouts and pauses must fit within 150 seconds
per region. Unavailable or mismatched regions are reported separately.
These are data center measurements. A Ray ID identifies the responding
Cloudflare location, which can differ from the Machine location.
