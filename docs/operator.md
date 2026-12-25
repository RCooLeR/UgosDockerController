# Operator guide

Run UgosDockerController as a single hardened container on your NAS, accessible on your **LAN only**.

## 1. Secrets

Create an operator secret file (at least 16 visible ASCII characters, single line) for Web UI sign-in, and optionally a distinct 32+ character bearer key per MCP client:

```sh
openssl rand -hex 24 > operator.key
openssl rand -hex 32 > developer.key
```

Mount the secrets folder read-only at `/run/secrets/ugos-docker-controller`.

## 2. Configuration

Minimal `config.json` (see [deploy/config.example.json](../deploy/config.example.json)):

```json
{
  "projects_root": "/volume1/docker",
  "operator_token_file": "/run/secrets/ugos-docker-controller/operator.key",
  "blocked_projects": [],
  "agents": [
    {
      "name": "developer",
      "key_file": "/run/secrets/ugos-docker-controller/developer.key",
      "allow_requests": false
    }
  ]
}
```

Fields:

- `projects_root` (required): host path containing your Compose stacks (e.g. `/volume1/docker` or `/volume2/docker`). Mount it read-only at the exact same path inside the container so relative Compose paths (`../volumes/...`) resolve identically on the host daemon.
- `operator_token_file` (required): file holding the operator Web UI token/password.
- `docker_socket` (optional): default `/var/run/docker.sock`.
- `state_dir` (optional): default `/tmp/ugos-docker-controller` (mode `0700`, holds `operator.sock` for CLI commands).
- `blocked_projects` (optional): extra project names to exclude from discovery and actions. The controller's own stack is always auto-blocked.
- `projects` (optional): explicit `{ "name", "path", "alias", "compose_file" }` entries for stacks that currently have zero containers or need a custom alias.
- `agents` (optional): MCP principals with `name`, `key_file`, optional `projects` allowlist (empty = all non-blocked projects), and `allow_requests` (default `false` = read-only).

## 3. Container permissions

Check the Docker socket owner and group on your NAS (or check via the UGOS Docker app):

```sh
stat -c '%u:%g %a' /var/run/docker.sock
```

Run the container with the UID that owns your Compose files (on UGREEN shares typically `user: "1000:10"`) and add the Docker socket GID via `group_add` (commonly `group_add: ["121"]` on UGOS Pro). Keep `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, and a `/tmp` tmpfs.

Bind port `9095` to your LAN IP or serve it behind a **LAN-only** reverse proxy. Do **not** expose `/` or `/api/` on a public tunnel.

## 4. Verify and use

In the container terminal:

```sh
ugos-docker-controller check
ugos-docker-controller healthcheck
ugos-docker-controller projects
```

Run a single-service uncached rebuild from the terminal with live output:

```sh
ugos-docker-controller rebuild myapp web
```

Or open `http://<nas-lan-ip>:9095` in your browser, sign in with your operator token, pick any project or single service, review the exact Docker Compose commands in the confirmation dialog, and watch live streamed build logs while the old container keeps running until the final swap.

## Notes

- If a reverse proxy (such as Nginx Proxy Manager) caches a container's internal IP for a fixed upstream name, reload or restart the proxy after recreating that upstream container.
- Restarting UgosDockerController clears in-memory job history and active browser sessions (simply sign in again).
