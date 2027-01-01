### htp

`htp` is a command-line tool for timing HTTP requests and comparing two
versions of an endpoint.

I wanted to know how fast [edede.com](https://edede.com/) was from different
parts of the world. How much of that time goes into opening a connection?
How much do I save if I reuse it?

### install

[Download htp](https://github.com/ededejr/htp/releases/latest) for macOS,
Linux or Windows. Unpack the archive and put the executable on your `PATH`.

With Go 1.26 or newer, you can install the current `main` branch from anywhere.

```sh
go install github.com/ededejr/htp@main
```

Make sure Go’s bin directory is on your `PATH`. It defaults to `$HOME/go/bin`
on macOS and Linux.

### use htp with an agent

Install the [htp skill](skills/htp/SKILL.md) in the project you want to test.

```sh
npx skills add ededejr/htp --skill htp
```

With both versions running locally, try this prompt.

> Compare `GET /search` on localhost ports 8080 and 8081. The change is on
> 8081. Use at most 100 attempts total. Did it get faster? Did more requests fail?

The skill can also read a trace or JSON report you paste in. To run a live
test, your agent needs the [htp executable](#install) on its `PATH`.

### time a request

```sh
htp https://edede.com/ --trace -n 2
```

Here are the two lines I look for, shortened from a run through a proxy.

```text
https://edede.com/ new … TLS=35.505ms first-byte=1.831997s … cache=HIT
https://edede.com/ reused … first-byte=78.973ms … cache=HIT
```

Both requests hit the cache. Only the first needed a TLS handshake.
To see what happens when you open a new connection each time, add `--fresh`.

```sh
htp https://edede.com/ --trace -n 2 --fresh
```

`first-byte` measures the wait until the response starts. `total` includes
the download. Both include any connection setup. Neither includes fetching
other page assets or rendering the page.

### compare two versions

Say you have the current version running on port 8080 and a change you
want to test on 8081.

```sh
htp compare http://localhost:8080/ http://localhost:8081/ \
  -n 50 -c 4 --rounds 2
```

`htp` runs the old version, the new one, then repeats in reverse order.
That’s 100 attempts per version, up to four at a time.

The delta is right minus left. A negative `p95 latency` means the new
version was faster at the 95th percentile. The default is time to first
byte. Use `--measure body` to compare full downloads.

**Check `failed` before `p95`.** In a separate local test, I slowed down
five of 50 requests until they timed out. Reported p95 fell from 56 ms to
7 ms. Only complete 2xx responses count toward latency, so the five
slowest requests dropped out of the calculation.

### test one endpoint

```sh
htp bench http://localhost:8080/ -n 100 -c 4 --rate 20
htp loadtest http://localhost:8080/ -n 100 -c 4 --rate 20
```

Each run starts up to 20 attempts per second across four workers.
`bench` times the first byte. `loadtest` times the whole response.
Both read the entire body, so a slow download affects throughput either way.

### measure several pages

Put one URL per line in `urls.txt`. All pages must share an origin.

```sh
htp routes urls.txt --passes 3 --rate 5 --seed 42 --json
```

This shuffles the list on each pass and starts up to five GETs per second.
You get one JSON line per attempt, including redirects. See the
[route limits and stop conditions](docs/reference.md#route-lists).

### measure from other regions

`htp` measures from the machine running it. Here’s how I’d collect five
samples on a host in London. Run the Docker and Fly examples from the
repository root.

```sh
docker build -t htp .
mkdir -p dist
docker run --rm htp https://edede.com/ -n 5 --interval 1s --json > dist/london.jsonl
```

Repeat in each region with a different filename. Each line records one
attempt. Count failures separately. Group the
[successful samples](docs/reference.md#read-a-trace) by `reused` before
comparing regions.

The [Fly example](examples/fly/README.md) builds its own image with
`htp` on `PATH`. You can skip the Docker steps above.
It starts a worker per region, collects results over a private network
and removes the workers. Put any htp request, `bench`, `loadtest` or `compare`
command after `--`. Each region runs the full command. This previews 20
requests in each of two regions without contacting Fly or the site.

```sh
go run ./examples/fly --regions iad,lhr --dry-run -- bench https://edede.com/ -n 20
```

To check several pages, give the controller a [list of URLs](examples/fly/README.md#measure-a-list-of-urls).

See the [CLI reference](docs/reference.md) for request options, JSON fields,
exit codes and how `htp` counts failures.

`htp` grew out of [Traffika](https://github.com/ededejr/traffika).
