## Quick overview

UgosDockerController is a single-container companion for the UGREEN UGOS Pro Docker app (and any Docker Compose host) that adds the rebuild operations missing from the native UI — without enabling SSH:

- **Rebuild a single service or a whole Compose project** while existing containers keep running until the final container swap:
  - Buildable service (`build:`): `docker compose build --pull --no-cache <service>` followed by `docker compose up --detach --force-recreate --no-build --no-deps <service>`
  - Image-only service: `docker compose pull <service>` followed by `docker compose up --detach --force-recreate --no-build --no-deps <service>`
  - Whole project: `pull --ignore-buildable` (when applicable) -> `build --pull --no-cache` (when applicable) -> `up --detach --force-recreate --no-build`
- **Restart** a single service or a whole project.
- **Auto-discovers UGOS Compose projects** directly from Docker Engine labels (`com.docker.compose.project`) and read-only Compose files under `projects_root`, automatically blocking its own stack so it cannot stop itself.
- **Three interfaces in one lightweight container**: LAN Web UI with live streamed build logs, container CLI over a private Unix socket, and a scoped MCP endpoint (`/mcp`, read-only by default with optional human-approved requests).

Images for `linux/amd64` and `linux/arm64` are published as `rcooler/ugos-docker-controller` with each tagged release.

- Source and documentation: [GitHub](https://github.com/RCooLeR/UgosDockerController)

## [Changelog](https://github.com/RCooLeR/UgosDockerController/releases)

### 1.0.0 - 2026-12-25

- First public release: direct Docker Engine Compose discovery, single-service and whole-project uncached rebuilds and restarts, embedded LAN Web UI with live SSE logs, container CLI over a private Unix socket, optional scoped MCP endpoint, and multi-arch images (`linux/amd64`, `linux/arm64`).

Full history: [GitHub Releases](https://github.com/RCooLeR/UgosDockerController/releases)

## Installation

### Docker Compose

Create a single-line operator password/token file (at least 16 visible ASCII characters) at `./secrets/operator.key`, create `./config/config.json` (below), and deploy as a Compose project on your NAS:

```yaml
services:
  ugos-docker-controller:
    image: rcooler/ugos-docker-controller:latest
    restart: unless-stopped
    # Match the UID that owns your Compose files and add the docker.sock GID
    # (on UGREEN UGOS Pro shares, files are typically 1000:10; check docker.sock GID).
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
    # Keep on your LAN only; never expose to the public internet.
    ports:
      - "9095:9095"
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      # Mount your Compose projects root read-only at the exact same host path
      # (e.g. /volume1/docker or /volume2/docker).
      - /volume1/docker:/volume1/docker:ro
      - ./config:/etc/ugos-docker-controller:ro
      - ./secrets:/run/secrets/ugos-docker-controller:ro
```

### Configuration (`./config/config.json`)

```json
{
  "projects_root": "/volume1/docker",
  "operator_token_file": "/run/secrets/ugos-docker-controller/operator.key",
  "blocked_projects": []
}
```

Change `/volume1/docker` to `/volume2/docker` if your Docker projects live on volume 2. The controller always auto-blocks its own Compose project.

Full configuration, MCP options, and security details: [README](https://github.com/RCooLeR/UgosDockerController/blob/main/README.md) · [Operator guide](https://github.com/RCooLeR/UgosDockerController/blob/main/docs/operator.md) · [Compose example](https://github.com/RCooLeR/UgosDockerController/blob/main/deploy/compose.example.yaml)

### Endpoints and CLI

```text
http://<nas-lan-ip>:9095/         Operator Web UI (token login, live SSE logs)
http://<nas-lan-ip>:9095/mcp      Optional scoped MCP endpoint (per-agent bearer key)
http://127.0.0.1:9095/healthz     Liveness probe
http://127.0.0.1:9095/readyz      Readiness probe (pings Docker Engine)
```

Container terminal CLI:

```sh
ugos-docker-controller check
ugos-docker-controller projects
ugos-docker-controller rebuild <project> [service]
ugos-docker-controller restart <project> [service]
```

## PS

- Because this container holds `/var/run/docker.sock`, keep port `9095` strictly on your private LAN and never expose the Web UI through a public reverse proxy or tunnel.
- Mount `projects_root` read-only at the exact same path as on the NAS host so relative bind mounts (`../volumes/...`) resolve identically on the Docker daemon.
- On UGOS Pro, check your Docker socket group with `stat -c '%u:%g %a' /var/run/docker.sock` if `group_add: ["121"]` differs on your firmware.

## Legal

MIT licensed. UgosDockerController is an independent open-source project and is not affiliated with, endorsed by, or sponsored by UGREEN or UGOS. Product names are trademarks of their respective owners and are used only to describe compatibility.
