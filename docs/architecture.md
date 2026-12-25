# Architecture

```mermaid
flowchart LR
    B[Operator Browser on LAN] -->|Token Cookie + CSRF| W[Web UI & /api]
    C[Operator Container CLI] -->|Private 0600 Unix Socket| L[Local API]
    A[MCP Client] -->|Bearer Key on /mcp| M[MCP Tools]
    W --> R[Runner & Request Queue]
    L --> R
    M -->|Read-only or Pending Request| R
    R --> D[Compose Discovery]
    D -->|Read-only GET| S[/var/run/docker.sock]
    D -->|Read-only YAML| F["/volume1/docker (projects_root)"]
    R -->|Fixed docker compose argv| S
```

## Discovery

UgosDockerController discovers projects directly from the Docker Engine (`GET /containers/json?all=1`) using the standard Compose labels written by the UGOS Docker app and Docker Compose:

- `com.docker.compose.project` — the exact project name UGOS runs (which overrides `name:` inside the Compose file).
- `com.docker.compose.project.working_dir` — host folder of the stack.
- `com.docker.compose.project.config_files` — Compose file path(s), falling back to standard Compose filenames inside `working_dir`.
- `com.docker.compose.service` — service key inside the Compose file.

Every discovered `working_dir` and Compose file is verified to resolve strictly inside `projects_root` after symlink resolution. Each Compose file is parsed with `gopkg.in/yaml.v3` solely for service names, `image`, and `build` presence — `.env`, `env_file`, and `secrets` files are never read by Go. Static entries under `projects` in `config.json` keep stopped stacks with zero containers visible or assign custom aliases.

## Self-protection

Before listing or running any operation, the controller blocks:

1. Its own Compose project, auto-detected from its container ID (`os.Hostname()` prefix match against Docker Engine).
2. Any project containing a container named `ugos-docker-controller` (or prefixed `ugos-docker-controller-` / `ugos-docker-controller_`).
3. Every project listed in `blocked_projects` in `config.json` (plus `ugos-docker-controller` itself).

## Fixed commands and streaming

All operations run via `exec.CommandContext` with explicit argv and a clean environment (`PATH`, `HOME=/tmp`, `DOCKER_CONFIG=/tmp/docker`, `COMPOSE_ANSI=never`, `NO_COLOR=1`, `BUILDKIT_PROGRESS=plain`):

| Action | Scope | Commands |
| --- | --- | --- |
| `rebuild` | Buildable service | `docker compose ... build --pull --no-cache <svc>` -> `up --detach --force-recreate --no-build --no-deps <svc>` |
| `rebuild` | Image-only service | `docker compose ... pull <svc>` -> `up --detach --force-recreate --no-build --no-deps <svc>` |
| `rebuild` | Whole project | `pull --ignore-buildable` (when image-only services exist) -> `build --pull --no-cache` (when buildable services exist) -> `up --detach --force-recreate --no-build` |
| `restart` | Single service / project | `docker compose ... restart [svc]` |

Only one job runs at a time (1-hour timeout). Combined stdout/stderr is held in a bounded 512 KiB ring buffer per job (50 jobs retained in memory) and fanned out live to Web UI SSE streams and CLI clients.

## Boundaries

- **Web UI**: Strict per-request nonce CSP with `require-trusted-types-for 'script'`, zero `innerHTML`, Fetch Metadata cross-site rejection (`Sec-Fetch-Site`), `HttpOnly; SameSite=Strict` HMAC session cookie, `X-CSRF-Token` on all mutating calls, rate-limited sign-in, and `Clear-Site-Data` on logout.
- **MCP**: Separate bearer keys (must not match the operator token), no `Origin` or query parameters, redacted responses (no host paths, Compose content, env values, or build logs), read-only unless `allow_requests: true` is set — and even then only queues 10-minute pending requests for operator approval.
