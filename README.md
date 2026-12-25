# UgosDockerController

A lightweight single-container companion for the **UGREEN UGOS Pro Docker app** (and any Docker Compose host) that adds the rebuild operations missing from the native UI — without enabling SSH.

Multi-arch images (`linux/amd64`, `linux/arm64`) are published on Docker Hub as [`rcooler/ugos-docker-controller`](https://hub.docker.com/r/rcooler/ugos-docker-controller).

## Why this exists

In the UGOS Pro native Docker app, **Project -> Compose configuration -> Redeploy** only offers a single **"Pull the latest image"** checkbox for the whole project. It does not offer:

- `docker compose build --pull --no-cache` for local `Dockerfile` (`build:`) services
- `--force-recreate` when local source files, `Dockerfile`, or `.env` changed without changing `docker-compose.yaml`
- **Single-service rebuild or update** inside a multi-service Compose stack
- **Build-while-running**: without SSH, forcing an uncached local rebuild requires manually stopping the container, deleting it, deleting the image, and redeploying — keeping your service offline for the entire build

UgosDockerController runs those fixed Docker Compose sequences directly against `/var/run/docker.sock` so the new image is pulled or built **while your existing container stays running**, cutting downtime down to the final container swap:

- **Rebuild single buildable service:** `docker compose ... build --pull --no-cache <service>` -> `up --detach --force-recreate --no-build --no-deps <service>`
- **Rebuild single image-only service:** `docker compose ... pull <service>` -> `up --detach --force-recreate --no-build --no-deps <service>`
- **Rebuild whole project:** `pull --ignore-buildable` (when applicable) -> `build --pull --no-cache` (when applicable) -> `up --detach --force-recreate --no-build`
- **Restart:** single service or whole project (`docker compose ... restart [service]`)

## Interfaces

1. **LAN Web UI (`/`)**: Lists all auto-discovered UGOS Compose projects and services, lets you filter by project/service/container name, previews the exact commands in a confirmation dialog, streams live build output (SSE), supports canceling a running job, and displays recent job history. Protected by an operator token/password from `operator_token_file`.
2. **Container CLI**: Run directly inside the container terminal over a private `0600` Unix socket:
   - `ugos-docker-controller projects`
   - `ugos-docker-controller rebuild <project> [service]`
   - `ugos-docker-controller restart <project> [service]`
   - `ugos-docker-controller jobs` / `job <id> [--follow]` / `cancel <id>`
   - `ugos-docker-controller requests` / `approve <id>` / `reject <id>`
3. **Scoped MCP endpoint (`/mcp`)**: Optional per-agent bearer keys, **read-only by default** (`list_projects`, `get_project`, `list_jobs`, `get_job`, with host paths, Compose YAML, secrets, and build logs redacted). Setting `allow_requests: true` adds `request_action` and `get_request`, which queue a 10-minute pending request for the operator to approve in the Web UI or CLI — agents never execute Docker commands directly.

## Quick start

1. Create a secret file `./secrets/operator.key` containing a single-line token/password (16–256 visible ASCII characters).
2. Create `./config/config.json`:

```json
{
  "projects_root": "/volume1/docker",
  "operator_token_file": "/run/secrets/ugos-docker-controller/operator.key",
  "blocked_projects": []
}
```

3. Deploy with Docker Compose (adjust `/volume1/docker`, `user`, and `group_add` for your NAS; see [deploy/compose.example.yaml](deploy/compose.example.yaml)):

```yaml
services:
  ugos-docker-controller:
    image: rcooler/ugos-docker-controller:latest
    restart: unless-stopped
    user: "1000:10"
    group_add: ["121"]
    init: true
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    pids_limit: 512
    stop_grace_period: 60s
    tmpfs:
      - /tmp:rw,noexec,nosuid,nodev,size=128m,mode=1777
    ports:
      - "9095:9095"
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - /volume1/docker:/volume1/docker:ro
      - ./config:/etc/ugos-docker-controller:ro
      - ./secrets:/run/secrets/ugos-docker-controller:ro
```

4. Open `http://<your-nas-lan-ip>:9095` and sign in with your operator token.

## Security model

- Mounts `projects_root` **read-only** at the same path as on the host so relative bind mounts resolve identically without allowing any file edits.
- Automatically detects and blocks its own Compose project (plus `blocked_projects` and any `ugos-docker-controller*` container) so it cannot stop or rebuild itself.
- Runs fixed `docker compose` argv commands only (no shell, no arbitrary flags, one job at a time).
- **Keep LAN-only:** this container holds `/var/run/docker.sock` (host-root equivalent). Never expose the Web UI on a public reverse proxy or tunnel.

## Documentation

- [Architecture and discovery](docs/architecture.md)
- [Operator setup and NAS guide](docs/operator.md)
- [Development and verification](docs/development.md)
- [Changelog](CHANGELOG.md)

## License

[MIT](LICENSE). UgosDockerController is an independent open-source project and is not affiliated with, endorsed by, or sponsored by UGREEN or UGOS.
