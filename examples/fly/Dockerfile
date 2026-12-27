FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY lib ./lib
COPY cmd ./cmd
COPY examples/fly/internal/probe ./examples/fly/internal/probe
COPY examples/fly/worker ./examples/fly/worker
ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH
RUN go build -trimpath -ldflags="-s -w" -o /htp .
RUN go build -trimpath -ldflags="-s -w" -o /htp-worker ./examples/fly/worker

FROM scratch
ENV PATH=/usr/local/bin
COPY --from=build /htp /usr/local/bin/htp
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /htp-worker /htp-worker
USER 65532:65532
ENTRYPOINT ["/htp-worker"]
