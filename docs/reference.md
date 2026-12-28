### cli reference

[Back to htp](../readme.md)

### send a request

```sh
./htp http://localhost:8080/
./htp http://localhost:8080/ -X HEAD
./htp http://localhost:8080/items -H 'X-Test: demo' --data '{"item":"book"}'
./htp http://localhost:8080/ --count 5 --interval 1s --json
```

A single GET prints the status and body. HEAD prints the status and headers.
Use `--trace` for timings or `--json` for one sample per line. Choose a
positive count (`-n`, `--count`) or `--duration` to repeat. Attempts run
one at a time and continue after failures. `--interval` adds a pause
between them. Redirects and retries can send several HTTP requests
during one attempt.

| Option | Effect |
| --- | --- |
| `-X`, `--method` | Defaults to GET, or POST with nonempty `--data`. The default body type is `application/json`. |
| `-H`, `--header` | Repeat for each header. Set `Host` and `User-Agent` at most once each. |
| `--timeout` | Defaults to 10s per attempt, including redirects, decoding and body output. |
| `--protocol` | `auto` negotiates, `http/1.1` disables HTTP/2 and `h2` requires HTTP/2 over TLS. |
| `--fresh` | Gives each attempt its own connection pool. DNS and CDN caches can still be warm. |
| `--compression` | Enables automatic gzip negotiation and decompression. |
| `--tag-param KEY` | Sets the query parameter to a sequence number. This can change the cache key. |

`--data` sets the request body except in `routes`, which only sends GETs. The shortcut `-d` means data for
a direct request and duration for `bench`, `loadtest` and `compare`.

Encode query spaces as `%20` or `+`. Use ports 1 through 65535. A `Host`
override accepts a hostname or bracketed IPv6 address with an optional port.
`htp` sets the body length. An explicit `Content-Length` must be a single
decimal value matching the byte count. `Transfer-Encoding` and `Trailer`
overrides are rejected.

### read a trace

`first-byte` and `total` include redirects and retries. A 103 Early Hints
response can supply the first byte. DNS, TCP, TLS, peer address and reuse
describe the final hop. `htp` omits phases it didn’t observe or couldn’t
tie to the connection that served the request.

A connection counts as new on first use, even if a different request
started the dial. A warm-up or a failed attempt can use it first. For
strict HTTP/2 through an HTTPS proxy, `htp` uses Go’s reuse flag and omits
setup timings. `viaProxy` records the route even if setup fails. The peer
can be the proxy.

In direct `--json` output, a successful sample has a `status` from 200 to
299 and no `error` field. Check both. A truncated 200 still has
`status: 200`, and a failed dial can have `reused: false` even though
there was no connection.

### choose a workload

| Command | Default budget | Latency |
| --- | --- | --- |
| `bench` | 10 seconds | First byte |
| `loadtest` | 1,000 requests | Complete body |
| `compare` | 10 seconds per side per round | First byte |

- Set `-n` (`--requests`) or `-d` (`--duration`) to replace the default.
  Each must be positive when supplied.
  With both, the first limit stops new attempts. Active ones finish under
  their own deadlines. Interrupting cancels them.
- `-c` limits concurrent requests, including HTTP/2 streams. Zero selects
  up to 16 workers per available Go CPU, capped at 256. With a fixed count,
  the default aims for ten attempts per worker. Set `-c` explicitly when
  comparing machines.
- `--rate` paces starts across all workers. Zero disables pacing. Missed
  starts don’t accumulate. Requests can still arrive close together.
- `--warmup N` sends N extra attempts before each run. They share the
  measured run’s pool unless you use `--fresh`. They stay out of the report.
  Warm-ups and rounds repeat writes. Use disposable data and only load
  endpoints you have permission to test.
- `--measure headers` times the first byte. `--measure body` times completion.
  Both read the entire response. `-v` logs attempts to stderr and can slow a run.

For an HTTP/1.1 redirect between two hosts or ports, one idle slot can
force a reconnect on every hop. Try `-c 1 --max-idle-conns 2 --warmup 1`.
The limit applies across hosts per transport. Zero uses concurrency.
A positive limit conflicts with `--fresh` and appears in `settings.maxIdleConns`.
HTTP/2 can keep multiplexed connections separately.

`compare` validates both targets before warm-up. Each run gets a separate
pool. With `--rounds 2` the order is A, B, B, A. Each side combines counts,
wall times and latency histograms across rounds. Labels omit credentials,
queries and fragments. Use left and right to distinguish query variants.

### read a report

`bench` and `loadtest` write one summary with `--json`. For `compare`, read
`left.summary` and `right.summary`. Summary latencies use milliseconds.
Direct samples use nanoseconds (`firstByteNs`, `totalNs`).

| Field | What it counts |
| --- | --- |
| `requestsPerSecond` | All measured attempts per second, including failures. |
| `successesPerSecond` | Completed 2xx responses per second. Only these contribute latency and body bytes. |
| `failures` | HTTP and transport failures. A complete 503 is an HTTP failure. A truncated 200 is a transport failure and still appears under status 200. |
| `pacing.idealStarts` | Possible starts at the requested rate, including the immediate first attempt. |
| `pacing.maxGapMs` | Longest gap between starts within a run. Omitted without a pair. |

With `--rate` and a duration limit, compare `requests` with `pacing.idealStarts`
to spot missed starts. With only a count limit, the ideal is always the
requested count per run. Look at `pacing.maxGapMs` for stalls. Comparisons
sum the ideal counts per side and keep the largest gap within a run.

A 101 protocol switch closes the connection and counts as an HTTP failure.
Byte counts exclude headers and reflect the body after transparent decompression.
A blocked writer can delay return past the deadline. The resulting timeout
retains the status and bytes written.

With no successes, `latency` is null. If either side has none, `delta` is null.
Percentiles use nearest ranks in 100 µs buckets, with midpoints clamped to the
observed range. A few samples tell you little about p99.

### route lists

Run `htp routes urls.txt` or pipe a list into `htp routes -`. Each nonblank
line must be an absolute HTTP or HTTPS URL without credentials or a
fragment. All URLs must share a scheme, host and effective port. The list
can contain up to 256 KiB. The CLI checks it before sending a request.

Each pass visits the lines in order. Use `--passes` to repeat the list or a
nonzero `--seed` to shuffle each pass reproducibly. The default is one pass.
The limit is 3,000 attempts across all passes.

Requests run one at a time with a five-second timeout. `--rate` limits starts
per second (default 5). Use `--timeout`, `--protocol`, `--fresh` and
`--compression` as for direct requests. `--json` writes one sample per line.
A 403, a 429 or four consecutive server or transport errors end the run
early. Exit 2 includes failures such as redirects. Completed samples stay
on stdout.

### redirects and proxies

`htp routes` records redirects without following them. Other commands
follow up to nine redirects. It rejects malformed URLs and HTTPS to
HTTP downgrades. Same-origin redirects can replay a body.

When the scheme, hostname or effective port changes, `htp` follows only
a bodyless GET or HEAD. A 303 can turn POST into GET. A 307 or 308 that
would replay POST across origins fails. After crossing origins, `htp` drops
caller headers, the Host override, URL credentials and Referer for the
rest of the chain.

`htp` checks the initial proxy during setup. It accepts HTTP, HTTPS, SOCKS5
and SOCKS5H. Only the initial HTTP or HTTPS proxy can receive
`Proxy-Authorization`, on a forward request or CONNECT. Proxy URL credentials
take precedence. Bypasses, other proxies and tunneled origins never receive
that header.

### use in scripts

| Exit | Meaning |
| --- | --- |
| 0 | Success |
| 1 | Configuration or execution error |
| 2 | Failed attempts or no successes. You can still read the results on stdout. |
| 3 | Output exceeded `HTP_MAX_OUTPUT_BYTES`. Discard both streams. |
| 130 | Interrupted |

Set `HTP_MAX_OUTPUT_BYTES` to a positive byte count to cap the combined
stdout and stderr of a measurement. By default there’s no cap. A request
may already have reached the server when the limit stops the command.

Inspect output before sharing. URLs can include queries. Traces use standard
status phrases and omit `CF-Ray` and `CF-Cache-Status` on transport or output
errors. Plain responses and raw library headers retain the server’s data.

The [container](../Dockerfile) runs `htp` directly as a non-root user. It
contains the static binary and HTTPS trust roots. It has no shell or listening
port. Without arguments it prints help. Keep secrets out of job arguments
and logs.

### check a local build

```sh
go test -race ./...
go vet ./...
go test ./lib -run '^$' -bench SingleWorkerRecorder -benchmem
mkdir -p dist
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o dist/htp-linux-amd64 .
```

Tests use local servers and simulate the Fly API. The recorder benchmark
measures statistics collection for ten synthetic responses without network I/O.
