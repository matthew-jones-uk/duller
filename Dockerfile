# syntax=docker/dockerfile:1

# Build on the build machine's platform and cross-compile for the target, so
# multi-platform builds (docker buildx --platform linux/amd64,linux/arm64)
# don't need emulation.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/duller ./cmd/duller

# distroless/static has CA certificates (needed for registries over HTTPS) and
# nothing else. It runs as root, which access to the Docker socket normally needs.
FROM gcr.io/distroless/static
COPY --from=build /out/duller /duller
ENTRYPOINT ["/duller"]
