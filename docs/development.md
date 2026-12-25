# Development

## Build and verify

Use Linux with Go matching [go.mod](../go.mod).

```sh
gofmt -s -l cmd internal
go mod tidy -diff
go vet ./...
go test -race -count=1 ./...
staticcheck ./...
govulncheck ./...
CGO_ENABLED=0 go build -trimpath -mod=readonly -o /dev/null ./cmd/ugos-docker-controller
```

For Docker, Compose and release checks:

```sh
docker compose -f deploy/compose.example.yaml config --quiet
docker buildx build --check .
docker buildx build --check -f Dockerfile.goreleaser .
```

## Code map

| Package | Responsibility |
| --- | --- |
| `cmd/ugos-docker-controller` | Signal handling and exit status |
| `internal/buildinfo` | Build version/revision injected via `-ldflags` |
| `internal/config` | Strict JSON config loading, defaults, validation and secret readers |
| `internal/compose` | Read-only Docker Engine discovery, path confinement, YAML service parsing, self-protection and fixed Compose command planning |
| `internal/runner` | Serialized job execution, live ring-buffered log streaming, cancellation and MCP pending-request queue |
| `internal/httpapi` | Embedded Web UI (`ui/`), operator auth/CSRF/SSE API, MCP server (`kit/mcpx`) and Unix-socket CLI client |
| `internal/app` | CLI dispatch, startup wiring, healthcheck and graceful shutdown |
