# syntax=docker/dockerfile:1
# check=error=true
# Single-container UgosDockerController: Go server (Web UI, API, MCP, CLI) + Docker Compose & Buildx CLI.

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24@sha256:b06f2e2c1335c73a9a528db388690cf5190e2d93d1352bfe962ddd2cfc21b968 AS build
ENV GOTOOLCHAIN=local
WORKDIR /src
COPY --link go.mod go.sum ./
RUN --mount=type=cache,id=ugos-docker-controller-go-mod,target=/go/pkg/mod,sharing=locked \
    go mod download
COPY --link cmd ./cmd
COPY --link internal ./internal
ARG TARGETOS TARGETARCH
ARG VERSION=dev
ARG REVISION=unknown
ARG CREATED=unknown
RUN --mount=type=cache,id=ugos-docker-controller-go-mod,target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,id=ugos-docker-controller-go-build,target=/root/.cache/go-build,sharing=locked \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath \
    -ldflags="-s -w -X github.com/RCooLeR/UgosDockerController/internal/buildinfo.Version=${VERSION} -X github.com/RCooLeR/UgosDockerController/internal/buildinfo.Revision=${REVISION} -X github.com/RCooLeR/UgosDockerController/internal/buildinfo.Created=${CREATED}" \
    -o /out/ugos-docker-controller ./cmd/ugos-docker-controller

FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS runtime
ARG VERSION=dev
ARG REVISION=unknown
ARG CREATED=unknown
LABEL org.opencontainers.image.title="UgosDockerController" \
      org.opencontainers.image.source="https://github.com/RCooLeR/UgosDockerController" \
      org.opencontainers.image.version=$VERSION \
      org.opencontainers.image.revision=$REVISION \
      org.opencontainers.image.created=$CREATED
RUN apk add --no-cache docker-cli docker-cli-compose docker-cli-buildx \
    && addgroup -S -g 10001 controller \
    && adduser -S -D -H -u 10001 -G controller controller \
    && mkdir -p /etc/ugos-docker-controller /run/secrets/ugos-docker-controller
COPY --link --from=build --chmod=0555 /out/ugos-docker-controller /usr/local/bin/ugos-docker-controller
ENV UGOS_DOCKER_CONTROLLER_LISTEN=0.0.0.0:9095
USER 10001:10001
EXPOSE 9095
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --start-interval=2s --retries=3 CMD ["ugos-docker-controller", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/ugos-docker-controller"]
CMD ["serve"]
