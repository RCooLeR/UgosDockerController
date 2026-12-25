# syntax=docker/dockerfile:1
# check=error=true
# Single-container UgosDockerController: Go server (Web UI, API, MCP, CLI) + Docker Compose & Buildx CLI.

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS build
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

FROM alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf AS runtime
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
