# Changelog

All notable changes to UgosDockerController are documented in this file.

## [1.0.0] - 2026-12-25

### Added

- Direct Docker Compose project and service discovery from `/var/run/docker.sock` (`com.docker.compose.project` labels) and read-only Compose YAML parsing under `projects_root`.
- Single-service and whole-project uncached rebuilds (`pull --ignore-buildable` / `build --pull --no-cache` followed by `up --detach --force-recreate --no-build [--no-deps]`) that keep existing containers running until the final swap.
- Single-service and whole-project restarts (`docker compose restart`).
- Automatic self-protection blocking the controller's own Compose project and any project in `blocked_projects`.
- Embedded LAN Web UI with operator token authentication, CSRF protection, strict nonce CSP, project/service/container filter, command-preview confirmation dialog, live SSE build output streaming, job cancellation, and job history.
- Container CLI commands over a private mode-`0600` Unix socket (`projects`, `rebuild`, `restart`, `jobs`, `job`, `cancel`, `requests`, `approve`, `reject`, `check`, `healthcheck`, `version`).
- Scoped MCP endpoint (`/mcp`) with per-agent bearer keys, read-only by default, and optional 10-minute pending requests (`allow_requests: true`) requiring human operator approval.
- Multi-arch Docker image (`linux/amd64`, `linux/arm64`) published as `rcooler/ugos-docker-controller`.
