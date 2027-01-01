---
name: htp-dev-package
description: Build or troubleshoot the htp executable, Go toolchain, Docker image or GoReleaser archives. Use for cross-compilation and container startup failures.
metadata:
  internal: "true"
---

# Package htp

Read the [principles](../references/principles.md) and
[build instructions](../../../readme.md). Identify the artifact first.

- **Binary.** [go.mod](../../../go.mod) sets the Go minimum. Check it against
  the [Dockerfile](../../../Dockerfile) builder when upgrading. Build the
  root package. The Fly example builds a controller and a worker.
  Inspect the root dependency list for accidental imports of either.
- **Container.** The builder runs on the build platform and cross-compiles
  for the target with CGO disabled. New build inputs must pass both
  [.dockerignore](../../../.dockerignore) and the Dockerfile's explicit
  copy steps. Keep the runtime non-root with HTTPS trust roots, an `/htp`
  entrypoint and help by default. The `scratch` image contains the static
  binary and the builder's CA bundle. Test HTTPS without assuming a shell.
- **Regional worker.** Build [its Dockerfile](../../../examples/fly/Dockerfile)
  with the repository root as context. Build both binaries from the same checkout.
  Keep `/htp-worker`, `/usr/local/bin/htp` on `PATH` and the CA bundle in a
  non-root scratch image. See the [Fly runbook](../../../examples/fly/README.md)
  for the private network, image tag and controller prerequisites.
- **Archives.** [.goreleaser.yaml](../../../.goreleaser.yaml) defines target
  systems, archive names and checksum output. Its pre-build hooks run
  module tidy and generation. Review any resulting diff. Keep generated
  binaries and `dist/` out of commits per [.gitignore](../../../.gitignore).

Check locally without publishing. Use a temporary directory to avoid
overwriting an existing build.

```sh
go mod verify
go list -deps .
out=$(mktemp -d)
go build -trimpath -o "$out/htp" .
"$out/htp" --help
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$out/htp-linux-amd64" .
```

With Docker available, verify the image separately.

```sh
docker build --pull -t htp:local .
docker run --rm htp:local
docker run --rm htp:local bench --help
```

For publishing a probe image or diagnosing placement, continue with
[Measure regions](../htp-dev-regions/SKILL.md). A cross-build alone leaves
the image and its runtime dependencies untested.
