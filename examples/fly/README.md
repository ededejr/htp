### run htp on Fly Machines

Run these commands from the repository root. The [controller](main.go) runs
on your computer. Each region gets one disposable [worker](worker/main.go)
that runs the same htp command and returns its output over Fly’s
[private network](https://fly.io/docs/networking/private-networking/).

Build the [worker](Dockerfile) and controller from the same checkout.
The worker build installs the CLI at `/usr/local/bin/htp` and puts it on
`PATH`. You can skip building the [standalone image](../../Dockerfile).
The worker starts `htp` once per plan, passes arguments directly and
collects stdout, stderr and the exit code. `--local` runs the same command
in the controller, so you don’t need to install anything besides Go to try it.

### preview the regional run

```sh
go run ./examples/fly https://edede.com/ --regions all --dry-run
```

The dry run contacts neither Fly nor the target. It checks the URL with the
same rules as htp. Use ports from 1 to 65535 and encode spaces in query
strings as `%20` or `+`. With the default settings,
the plan covers six locations, five GETs per location and a 250 ms pause
between GETs. Each request has a five-second timeout.

To check the report format on this computer, run the following command. It
makes three real requests from here without creating a Machine. Local and
remote runs share a 2 MiB limit on the encoded batch for each region. If
the local batch exceeds this limit, the compiled controller exits 1 and
writes a diagnostic to stderr without a report. Both modes skip encoding
a sample when its raw strings already exceed the remaining budget. The
limit applies to the encoded batch, including JSON escaping and newlines.

```sh
go run ./examples/fly https://edede.com/ --local --fresh -n 3 --json
```

### run an htp command

Put the controller flags before `--` and the arguments you’d usually pass
to `htp` after it. These previews check the command without sending requests.

```sh
go run ./examples/fly --dry-run --regions iad,lhr -- https://example.org/ -X HEAD
go run ./examples/fly --dry-run --regions iad,lhr -- bench https://example.org/ -n 20 --rate 5
go run ./examples/fly --dry-run --regions iad,lhr -- loadtest https://example.org/ -n 50 -c 4
go run ./examples/fly --dry-run --regions iad,lhr -- compare https://example.org/a https://example.org/b -n 10 --rounds 2
```

Each region runs the full command. The last example makes 80 attempts
across two regions, two URLs and two rounds. Warmup requests add traffic
on each side of every round. A POST runs in every selected region too.
Check the method, targets and limits before removing `--dry-run`.
Use `--local` to run once from this computer.

Without the controller’s `--json`, stdout contains the original htp output
in region order. The controller prints region labels to stderr for multiple
regions. Use `--json` after `--` for htp’s own JSON. Use it before `--` for one
document with the parsed plan and a result per region. Each `command`
contains `exitCode`, `stdout` and `stderr`. Both streams use base64 so binary
bodies round-trip. After setup, this command decodes each regional report in order.

```sh
go run ./examples/fly --json --regions iad,lhr -- bench https://example.org/ -n 20 --json |
  jq '.results[] | {region, error, report: (.command.stdout? | if . then @base64d | fromjson else null end)}'
```

### measure a list of URLs

Give `--urls` one absolute HTTP or HTTPS URL per line. All URLs must share an
origin. Blank lines are ignored. Each pass visits every line once. Here’s
a preview of 12 attempts across two regions.

```sh
printf '%s\n' https://example.org/ https://example.org/about > urls.txt
go run ./examples/fly --regions iad,lhr --dry-run --urls urls.txt --passes 3 --rate 5 --seed 42 --json
```

The controller reads the file locally and sends the URLs over the private
connection. Each worker feeds them to `htp routes -` on stdin. Use `--urls`
for lists on Fly so the worker never has to open a local path.

`htp routes` sends sequential GETs and records redirects without following
them. It reuses connections unless you pass `--fresh`. By default it makes
one pass in file order at up to five starts per second per region. Slow
responses reduce the rate. A nonzero seed shuffles each pass independently
using a different seed per region. Orders can coincide, especially for
short lists. Keep the region order and seed to reproduce the sequence. Use `--json` to inspect individual samples.

A 403, a 429 or four consecutive server or transport failures stop that
region. The report keeps the completed samples and the controller exits 2.
The other regions continue. Each region allows up to 3,000 attempts in
list mode. Both lists and commands after `--` have a 256 KiB encoded plan
limit and a 15-minute execution deadline. Each argument must be valid UTF-8,
shorter than 128 KiB and free of NUL bytes. Leave room for slow responses.
If the deadline or output limit is reached, earlier requests may already
have run even when the region has no usable report.

### prepare Fly once

Remote runs need `fly` on PATH, WireGuard connectivity and a Unix socket
in the local temporary directory. These instructions were tested with
flyctl 0.4.59 on macOS. Run `fly auth login` first.

Use a dedicated app with no secrets, services or public IPs. Machines
inherit app secrets. Use a trusted image. The original single-URL form
puts its URL in Machine configuration. The encoded `HTP_PLAN` entry,
including JSON escaping, must fit in 128 KiB. Use a public URL without credentials
or sensitive query parameters. Command arguments can be visible in shell
history and in process listings on your machine and the worker. Results can contain query strings,
response headers and bodies. Treat them as private. Builds and Machines can incur
[Fly charges](https://fly.io/docs/about/pricing/).

Choose a unique app name. Give the app its own private network to isolate
it from other apps in the organization. Build and push the worker without
deploying a service.

```sh
export HTP_FLY_APP="your-unique-probe-app"
fly apps create "$HTP_FLY_APP" --network "$HTP_FLY_APP"
export HTP_FLY_IMAGE="registry.fly.io/$HTP_FLY_APP:worker-v1"
fly deploy . --config examples/fly/fly.toml --app "$HTP_FLY_APP" --remote-only --build-only --push --image-label worker-v1
```

For a local Docker build, replace the last command with the following.

```sh
fly auth docker
docker buildx build --pull --platform linux/amd64 --push -f examples/fly/Dockerfile -t "$HTP_FLY_IMAGE" .
```

Use a new tag for each image update. Check `fly ips list -a "$HTP_FLY_APP"`
to verify that the app has no public IPs.

### run the regional controller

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

### how results stay private

The controller uses the [Machines API](https://docs.fly.io/machines/api/machines-resource)
to create a stopped Machine with no services or restarts. It checks the
region and private IPv6 address, then starts [fly proxy](https://docs.fly.io/flyctl/cmd/fly_proxy)
to that specific address over WireGuard. The local end is a Unix socket in
a private temporary directory. The controller starts the Machine only
after the proxy binds the socket.

The worker checks its region and binds only to its Fly private IPv6
address on port 8080. Other peers on the network may reach that socket.
All endpoints require a random token unique to the Machine. Only its
SHA-256 digest goes into the Machine configuration.

For `--urls` or a command after `--`, the controller sends the plan through
the tunnel with `PUT /plan`. The worker accepts one plan, acknowledges an
identical retry without repeating the operation, and rejects changes.
It exits after 45 seconds if no plan arrives. The original single-URL form
measures before opening the socket.

The controller retries interrupted `GET /results` reads without repeating
the operation. It checks the command result or validates the sequence of
samples before sending `POST /ack`. The worker exits after acknowledgment or 45 seconds
after measurement, and Fly removes the Machine. Missing or invalid batches
produce a regional error. A lost acknowledgment or cleanup error preserves
the verified samples and reports the error. If a remote batch exceeds
2 MiB, the worker discards it and returns HTTP 413 to the authenticated
controller. The report includes a regional error and keeps the other
regions’ results. There is no persistent result store. The compiled
controller exits 2 when a report includes a failed attempt or region.
`go run` reports that exit code in its diagnostic.

The controller keeps raw provider errors out of reports and suppresses
HTTP library logs that can include response bytes. It still reports the
failed operation, HTTP status when available and cleanup failures.

The controller gives each probe a random `htp-` name and an independent
`htp_probe` metadata value. It checks the name, metadata and ID before launch.
If the reply is lost or ambiguous, the controller reports the failed create
and looks up the metadata for cleanup only. It never repeats the create or
starts a recovered Machine. It retries an empty list and requests forced
deletion only when one valid ID matches both the name and the metadata.
Cleanup has its own ten-second deadline, even on cancellation.

If Fly cannot confirm ownership or deletion, or the controller was killed,
check `fly machine list -a "$HTP_FLY_APP"`. Verify the probe name before
running `fly machine destroy MACHINE_ID --force -a "$HTP_FLY_APP"`.

`all` is a fixed list of six [Fly regions](https://docs.fly.io/reference/regions)
(`sjc,iad,lhr,fra,sin,nrt`). Use `--regions iad,fra,nrt` or other explicit
codes to match the locations available to your account. By default, the
controller runs up to three Machines at once. Each run allows up to 32 regions.
The original single-URL form allows up to 100 requests per region, with
all timeouts and pauses fitting in 150 seconds. Unavailable or mismatched regions are reported separately.
These are data center measurements. A Ray ID identifies the responding
Cloudflare location, which can differ from the Machine location.
