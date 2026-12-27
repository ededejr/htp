### htp

Inspect an HTTP request, benchmark an endpoint or compare two versions.
All commands use the same Go HTTP client.
This project grew out of [Traffika](https://github.com/ededejr/traffika).

## Run in a container

The image runs `htp` directly. Pass the URL and flags after the image name.
With no arguments it prints help. Docker builds the binary with Go 1.26,
so you do not need Go on the host.

```sh
docker build --pull -t htp .
docker run --rm htp https://edede.com/ --trace
mkdir -p dist
docker run --rm htp https://edede.com/ --count 5 --interval 1s --json > dist/traces.jsonl
```

The final image uses `scratch` with only the static htp binary and a CA
certificate bundle for HTTPS. It runs as a non-root user and exits when
the command finishes. Run the executable directly since there is no shell.
It needs outbound network access and opens no listening ports. Use public
URLs without tokens if the platform logs the arguments or output. Run
benchmarks only against authorized endpoints.

### Measure across regions

Run the same image as a one-off job in each region. Supply the same URL
and flags, save stdout as JSON Lines and label each file with the region
where the job actually ran. Compare samples with `reused: false` separately
from those with `reused: true`. Use `--fresh` to measure new connections only.

The [Fly example](examples/fly/README.md) uses a separate worker image
and the same measurement library. Its controller pulls each batch over
Fly’s private network. The following preview needs Go and no Fly credentials.

```sh
go run ./examples/fly https://edede.com/ --regions all --dry-run
```

## Build locally

Use Go 1.26 or newer with the latest security patches.

```sh
go build -o htp .
./htp https://edede.com/ --trace
mkdir -p dist
./htp https://edede.com/ --count 5 --interval 1s --json > dist/traces.jsonl
```

A plain request streams the body to stdout after the status line. Use
`-X HEAD` for response headers, `--trace` for timings or `--json` for one
measurement per line. Repeats continue after failed attempts. Use `--count`
or `--duration` to repeat and `--interval` to wait between requests.
Explicit count and duration limits must be positive in every command.

```sh
./htp http://localhost:8080/items -H 'X-Test: demo' -d '{"item":"book"}'
./htp bench http://localhost:8080/ -n 100 -c 4 --warmup 5 --rate 20
./htp loadtest http://localhost:8080/items -X PUT --data '{}' -n 50 -c 2 --json
./htp compare http://localhost:8080/a http://localhost:8080/b -n 50 --rounds 2
```

### Request controls

| Flag | Behavior |
| --- | --- |
| `-X`, `--method` | Defaults to GET, or POST with a nonempty body. |
| `--data`, `-H` | Body and repeatable headers for direct and load commands. The default body content type is JSON. |
| `--timeout` | Entire request including redirects and downloads. Defaults to 10s. |
| `--protocol` | `auto` negotiates, `http/1.1` disables HTTP/2 and `h2` requires HTTP/2 over TLS. |
| `--fresh` | Isolates each request's connection pool. DNS and CDN caches may still be warm. |
| `--max-idle-conns N` | Limits idle HTTP/1.1 connections across hosts per transport. Zero uses concurrency. A positive value conflicts with `--fresh`. |
| `--compression` | Enables Go's automatic gzip negotiation and decompression. |
| `--tag-param KEY` | Opts into a per-request sequence in the query, replacing KEY. This changes cache keys. Leave it off for normal CDN comparisons. |

Use ports from 1 to 65535. Encode query spaces as `%20` or `+`.
Supply at most one `Host` override (a hostname or bracketed IPv6 address
with an optional port) and one `User-Agent`. htp sets the body length.
An explicit `Content-Length` must be a single decimal value matching the
body size in bytes. htp rejects `Transfer-Encoding` and `Trailer` overrides.

For direct requests `-d` means data. For bench, loadtest and compare it means
duration. Use `--data` for an unambiguous body. HTTP clients follow up to
nine redirects. A redirect or protocol-level retry can generate extra network
requests within a single measured attempt.

htp checks the initial proxy during setup and refuses redirects to
malformed URLs or from HTTPS to HTTP before sending the next request.
When the scheme, hostname or effective port changes, htp follows only a
bodyless GET or HEAD. It drops caller headers, the Host override, URL
credentials and Referer for the rest of the chain. A 303 can still turn
a POST into a GET. A 307 or 308 that would replay a POST to another
origin returns a redirect error. Same-origin redirects can replay the body.

htp accepts HTTP, HTTPS, SOCKS5 and SOCKS5H proxies.
`Proxy-Authorization` applies only to the initial HTTP or HTTPS proxy.
htp sends it on a forward request or on CONNECT, never to a direct or
tunneled origin. Proxy URL credentials take precedence. A bypass, a
different proxy or a SOCKS proxy won't receive that header.

## Benchmarks

When an HTTP/1.1 request redirects between two hosts or ports, a single idle slot
can evict the previous connection on every hop. For a warm comparison,
use `-c 1 --max-idle-conns 2 --warmup 1` on both sides. This can change
the number of TLS handshakes. Per-host and in-flight limits stay the same.
The flag sets Go's `Transport.MaxIdleConns`. HTTP/2 can keep multiplexed
connections separately, including when `auto` negotiates HTTP/2.
Load reports include `settings.maxIdleConns` for an explicit positive limit.

`bench` defaults to a ten-second first-byte test. `loadtest` defaults to 1,000
full-body requests. Explicit `-n` or `-d` replaces the default. With both,
issuing stops at the earlier limit and in-flight requests finish under their
individual deadlines. Interrupting the process cancels active requests.

- `-c` controls in-flight requests, including HTTP/2 streams. Automatic concurrency
  uses up to 16 workers per available Go CPU, capped at 256, and aims for ten
  requests per worker on fixed budgets. Set it explicitly for comparisons across machines.
- `--rate` paces starts across the entire worker pool. Zero disables pacing.
  A slow server can reduce the achieved rate. Missed starts do not accumulate
  into a burst when the server catches up. This limits when workers can start
  attempts. Network requests can still arrive close together.
- `--warmup N` runs N extra requests on the same pool before each measured run.
  They do not enter the measured duration, counts, failures or latency distribution.
  Warm-ups and comparison rounds also repeat writes. Use disposable test data.
- `compare` validates both request templates before sending any warm-ups
  or measured requests. It uses the bench defaults for each side.
  Labels keep the host and path but omit credentials, queries and fragments.
  Use left and right positions to distinguish query-only variants.
  `--rounds 2` runs A, B, B, A.
  Each run gets its own pool. Counts, wall times and histograms are merged per side.
  Deltas are right minus left, with a null delta if either side has no successes.
- `--json` writes one summary with run settings. `-v` writes diagnostics to stderr.
  Verbose output can reduce throughput.

### Reading a report

Only complete final 2xx responses contribute to latency, delivered body bytes
and successful throughput. A truncated 200 is a transport failure. Its status
still appears in the status counts. A completed 503 is an HTTP failure.
`failures` sums both categories. `requestsPerSecond` counts all attempts and
`successesPerSecond` counts completed successes. A run with no successes
has `latency: null`.

For a paced run, compare `requests` with `pacing.idealStarts`. The latter
counts how many attempts could start at the requested rate within the limits,
including the first immediate start. Failures still count as attempts.
`pacing.maxGapMs` gives the longest gap between consecutive starts in a run.
It's absent without a pair. Comparisons sum the possible starts and keep the
largest gap within a round. A stall can lower the start count even when p99
looks good.

The timeout covers draining, decoding and writing the response. A blocked
output writer can delay return. If it finishes after the deadline, htp records
a timeout and keeps the status and byte count.

`--measure headers` times the first response byte. `--measure body` times the
complete body. Both drain the response, so a slow download affects throughput.
First byte can include an informational response such as 103 Early Hints.
On a 101 protocol switch, htp closes the upgraded connection and records
an HTTP failure. Timings include redirects. DNS, TCP, TLS and reuse describe the
final hop. A socket is fresh on first acquisition, even if another request
started its dial. A warm-up or failed request can use it first. Setup timings
are omitted when htp cannot tie them to that attempt, including when it
borrows a socket or retries on another one. Strict HTTP/2 through an HTTPS
proxy uses Go's reuse flag and omits setup timings. `viaProxy` records the
selected route even if setup fails before a connection is acquired.
The connected peer can be the proxy. Byte counts reflect data delivered to
the reader after any transparent decompression, excluding headers.

Sample durations use nanoseconds (`firstByteNs`, `totalNs`). Summaries use
milliseconds. Percentiles use nearest ranks in 100 µs histogram buckets with
midpoint estimates clamped to observed extrema. Small samples are useful for
a quick comparison but give weak evidence about tail latency. HTTP timings
exclude browser rendering and subresources.

Exit status is 0 on success, 1 for configuration or execution errors, 2 for
reports containing failures or no successful measurements, and 130 on interrupt.
Inspect reports before sharing them. Successful URLs may contain query strings.
Traces use standard HTTP status phrases. On transport or output failure,
htp omits `CF-Ray` and `CF-Cache-Status` from diagnostics. Plain responses
and raw library headers still contain the server's original data.

## Verify locally

```sh
go test -race ./...
go vet ./...
go test ./lib -run '^$' -bench SingleWorkerRecorder -benchmem
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o dist/htp-linux-amd64 .
```

Tests use local HTTP and TLS servers. The Fly example tests simulate the
Machines API and a private proxy. They exercise the worker and the
compiled htp CLI against local servers. The recorder benchmark measures
statistics collection for ten synthetic responses and excludes network I/O.
