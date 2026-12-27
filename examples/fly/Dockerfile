FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY lib ./lib
COPY cmd ./cmd
COPY examples/fly/internal/probe ./examples/fly/internal/probe
COPY examples/fly/worker ./examples/fly/worker
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /htp-worker ./examples/fly/worker

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /htp-worker /htp-worker
USER 65532:65532
ENTRYPOINT ["/htp-worker"]
