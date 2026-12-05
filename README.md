<div align="center">
  <img src="assets/logo.png" alt="Repull Logo" width="400"/>
</div>

# Repull

A minimal Docker container auto-updater, a Watchtower alternative. It pulls the latest image for every opted-in container and recreates the container when the image has changed.

**Philosophy:** Keep It Simple, Stupid (KISS) — no web UI, no config files, no database, no third-party code.

## Design

Repull is built to keep its supply chain as short as possible, because it runs with full control over the Docker daemon:

- **No third-party Go modules.** `go.mod` has no requirements. The Docker Engine API is spoken by `internal/engine`, a small HTTP client written on the Go standard library (`net/http`, `encoding/json`, `crypto/tls`). There is no Docker SDK and no transitive module graph to audit or get compromised.
- **API version negotiation.** The client asks for Engine API 1.51 and steps down to the daemon's version when the daemon is older. Tested against Docker Engine 24 (API 1.43) through 29 (API 1.56).
- **Containers are recreated from their own inspect JSON.** The replacement's create request is the inspected `Config`, `HostConfig` and network endpoints passed through unchanged, minus a short list of runtime-only fields (the old container's ID file, console size, auto-generated hostname and aliases, and env/labels inherited from the old image). Every setting the daemon knows about carries over, including ones this code was never taught.
- **Hermetic, reproducible image build.** The builder image is pinned by digest, `GOTOOLCHAIN=local` prevents a toolchain download, and the `go build` step runs with `--network=none`. The binary is built with `-trimpath -buildvcs=false -s -w`, so building the same commit twice gives a byte-identical binary. The runtime image is `FROM scratch`: the binary, a CA bundle, and nothing else — no shell, no package manager. It runs as UID 1000.
- **Pinned CI.** The tests run in the same digest-pinned Go image as the build, with nothing downloaded; Renovate keeps the pin current, which is also how standard-library fixes arrive. Every CI image and GitHub Action is pinned by digest as well.
- **Small enough to read.** About 2,500 lines of Go, with a test suite of the same size that exercises the real request flow against a fake daemon.

## Features

- Opt-in only, via the `io.repull.enable=true` label
- Docker Compose aware: a service's containers are updated as one group, in deterministic order
- Multi-network containers keep their static IPs, aliases, gateway priority and configured MAC address
- Containers that share another container's network namespace (`network_mode: service:`) are rewired to the replacement
- Rollback: if the replacement fails to create or start, the old container is renamed back and restarted
- Interval or daily scheduled runs
- Dry-run mode and optional removal of replaced images
- Self-update
- Discord webhook notifications; a failure that repeats every run is sent once, until the group succeeds again
- Single static binary; `scratch` runtime image

## Quick Start

### Docker Compose

Repull runs as UID 1000 and the image has no users or groups, so it needs the socket's group ID to be added explicitly. Find it with `stat -c %g /var/run/docker.sock`.

```yaml
services:
  repull:
    image: fanuelsen/repull
    container_name: repull
    restart: unless-stopped
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
    group_add:
      - "988"  # GID of /var/run/docker.sock on this host
    environment:
      - REPULL_INTERVAL=300  # Check every 5 minutes
      # - REPULL_SCHEDULE=23:00  # Or run daily at 11 PM
      # - TZ=Europe/Oslo         # Time zone for the schedule (default UTC)
      # - REPULL_DISCORD_WEBHOOK=https://discord.com/api/webhooks/...
    labels:
      - "io.repull.enable=true"
    read_only: true
    cap_drop: [ALL]
    security_opt: [no-new-privileges:true]
    stop_grace_period: 60s  # at least the longest stop_grace_period among the containers repull updates
```

**Note:** Repull doesn't need internet access for pulling images — the Docker daemon on the host does the actual pulling. Repull only needs internet if you're using Discord webhook notifications.

A socket proxy in front of the daemon adds no protection here: repull has to create containers, and that alone is root on the host (see [Trust Model](#trust-model)).

### Binary

Download from [GitHub Releases](https://github.com/fanuelsen/repull/releases), or build it from source (see [Building](#building)):

```bash
sha256sum -c repull.sha256
sudo install -m 0755 repull /usr/local/bin/

# Run once
repull

# Run every 5 minutes
repull --interval 300

# Run daily at 11 PM
repull --schedule 23:00
```

## Usage

### 1. Label Your Containers

Add `io.repull.enable=true` to containers you want auto-updated:

```yaml
services:
  app:
    image: myapp:latest
    labels:
      io.repull.enable: "true"
```

| Label | Value | Description |
|-------|-------|-------------|
| `io.repull.enable` | `true` | Opt this container in to auto-updates |

### 2. Run Repull

```bash
# Single check
repull

# Continuous (every 5 minutes)
repull --interval 300

# Scheduled (daily at specific time)
repull --schedule 23:00

# With Discord notifications
repull --interval 300 --discord-webhook "https://discord.com/api/webhooks/..."

# Dry-run (preview only)
repull --dry-run

# Remove replaced images after updating (keeps disk usage in check)
repull --interval 300 --cleanup
```

## Configuration

| Flag | Env Variable | Description |
|------|--------------|-------------|
| `--interval N` | `REPULL_INTERVAL` | Run every N seconds (minimum 60; 0 = single run) |
| `--schedule HH:MM` | `REPULL_SCHEDULE` | Run daily at specific time, in the time zone given by `TZ` (UTC when unset) |
| | `TZ` | Time zone for `--schedule` and log timestamps, e.g. `Europe/Oslo`. The zone database is built into the binary; an unknown zone is a startup error. |
| `--discord-webhook URL` | `REPULL_DISCORD_WEBHOOK` | Discord webhook for notifications |
| `--dry-run` | `REPULL_DRY_RUN` | Preview changes without applying |
| `--cleanup` | `REPULL_CLEANUP` | Remove the replaced image after a successful update |
| `--docker-host HOST` | `DOCKER_HOST` | Docker daemon address: `unix://` (default `unix:///var/run/docker.sock`) or `tcp://`. `ssh://` and `http(s)://` are refused. |
| | `DOCKER_CERT_PATH` | Directory with `ca.pem`, `cert.pem` and `key.pem`. Enables TLS for `tcp://`; the server certificate is always verified. |
| | `DOCKER_API_VERSION` | Pin the Engine API version instead of negotiating it. Normally unnecessary. |
| | `DOCKER_CONFIG` | Directory holding the `config.json` with registry credentials (default `~/.docker`). |

Environment variables provide the defaults; an explicit flag wins. An invalid value in `REPULL_INTERVAL` or a boolean variable is a startup error, not a silent fallback.

**Note:** `--interval` and `--schedule` are mutually exclusive.

**Note:** Prefer `REPULL_DISCORD_WEBHOOK` over `--discord-webhook` for the webhook URL. CLI flags are visible to other processes via `/proc/<pid>/cmdline`, whereas environment variables are not.

**Note:** `HTTP_PROXY` / `HTTPS_PROXY` are ignored for the daemon connection. A proxy configured for the Discord webhook never sees Docker API traffic.

## How It Works

Each run:

1. Lists all running containers and keeps those labeled `io.repull.enable=true`
2. Groups them by Docker Compose project and service (a container outside Compose is its own group); groups are processed in sorted order
3. Pulls the group's image, sending the credentials from `config.json` for that registry
4. Compares each container's image ID against the ID the tag now points to. A container is outdated whenever the IDs differ — also if the image was pulled earlier by hand, or by a run that failed before recreating
5. Recreates each outdated container: stop (honouring its own stop timeout) → rename to `<name>-old-<id>` → create the replacement from the inspect JSON → connect the additional networks → start → remove the old container. If creating or starting the replacement fails, the old container is renamed back and started again
6. Recreates containers whose `network_mode` pointed at the old container, so they join the replacement's network namespace. This happens even when they are not labeled, and they are created from their image tag: if a newer image for that tag was already pulled by hand, they start on it
7. With `--cleanup`, removes the replaced image once every container in the group is updated

Containers created with `--rm` are recreated after Docker finishes removing the old container. Docker's normal cleanup of anonymous volumes still applies. If creating or starting the replacement fails, the removed container is no longer available for rollback.

On `SIGTERM` or `SIGINT` (`docker stop`, Ctrl+C) repull aborts a pull in progress and skips the groups it has not started. A recreation that has already begun is finished first, including the containers that share its network namespace: the daemon completes a container stop even when the request is abandoned, so bailing out there would leave the old container stopped under its original name. Give repull's own container a `stop_grace_period` at least as long as the longest one among the containers it updates (Docker's default is 10 seconds); otherwise `docker stop` kills repull in the middle of a recreation.

## Trust Model

- Repull runs whatever the tag points to at pull time. There is no digest pinning or signature verification — labeling a container extends full trust to its image publisher and registry, and a compromised upstream image is deployed automatically within one interval. Only label images you would also update by hand without inspecting.
- Docker merges image labels into container labels. An image that bakes in `LABEL io.repull.enable="true"` opts its containers into auto-update even though the label never appears in your compose file — check `docker inspect` if an unlabeled container is being updated unexpectedly.
- Repull pulls the image name exactly as the container has it. A locally built image named `mycompany/app` has no registry host, so the pull goes to Docker Hub — and whoever owns that name there gets their image deployed. Only label containers whose image name starts with your registry host, never ones built on the machine.
- Repull has to create containers, and a process that can do that can create a privileged one with host mounts, so treat repull as root on the host. A socket proxy does not change this: it can limit which endpoints are called, not what `POST /containers/create` does. Contain it with `cap_drop: [ALL]`, `read_only: true` and `security_opt: [no-new-privileges:true]` as in the example above; the `scratch` image makes all three cheap, since nothing inside needs to write or escalate.
- Names, labels and daemon error text are sanitized before they reach the log or a notification, and daemon error bodies are capped, so a hostile registry or image cannot inject terminal control sequences or dump large responses into them.

## Known Limitations

- An env var or label you set to exactly the image's default is indistinguishable from the default, and will follow the new image's default after an update.
- Anonymous volumes of replaced containers are not removed.
- A container whose image is pinned by digest (`image@sha256:…`) can never update; it is skipped, with a one-time warning in the log.
- A MAC address configured on a network endpoint is carried over on daemons with API 1.44 or newer (Docker 25+). Addresses of the form `02:42:` followed by the endpoint's IPv4 bytes are treated as daemon-generated and not carried, so the replacement gets one matching its own IP. A self-update never carries the address: old and new repull run side by side for a moment.
- Only `unix://` and `tcp://` daemon addresses are supported; `ssh://` is not.

## Self-Updates

Repull can update itself. If you add `io.repull.enable=true` to repull's own container, it will pull new images and recreate itself just like any other container. If you don't want repull to self-update, simply don't add the label — repull only touches containers that are explicitly opted in.

**Note:** Run only one repull instance per Docker daemon — two instances would race to update the same containers. At startup, repull removes containers left over from its own previous self-updates, identified by the `<name>-old-<id>` rename a self-update applies (not by label alone, so other containers are never touched).

## Private Registries

The Docker daemon does not store registry credentials — `docker login` saves them client-side in `~/.docker/config.json`, and every client (the Docker CLI, repull, ...) must send them along with each pull. Repull reads the same `config.json`, so private registries work as long as repull can see that file.

When running repull in a container, mount the config read-only:

```yaml
services:
  repull:
    image: fanuelsen/repull
    volumes:
      - ~/.docker/config.json:/home/repull/.docker/config.json:ro
    # ...
```

When running the binary directly, it just works for the user that ran `docker login`.

**Limitation:** only inline `auths` entries are supported (the default on Linux servers). Credential helpers (`credsStore` / `credHelpers`, e.g. Docker Desktop's keychain integration) are not — if your `config.json` uses one, create a config file with inline credentials for repull instead:

```bash
echo '{"auths":{"ghcr.io":{"auth":"'$(echo -n 'USERNAME:TOKEN' | base64)'"}}}' > /path/to/repull-docker/config.json
```

and mount it as shown above (or point the `DOCKER_CONFIG` environment variable at its directory).

**Security note:** credentials travel with every pull request over the `DOCKER_HOST` connection. On a `tcp://` host without TLS they cross the network in cleartext, so use TLS (`DOCKER_CERT_PATH`). Repull logs a warning when credentials are about to be sent over an unencrypted connection.

## Building

```bash
# Image (the only way the release image is built)
docker build --build-arg VERSION=1.2.3 -t repull:1.2.3 .

# Binary, same flags as CI
CGO_ENABLED=0 go build -tags timetzdata -trimpath -buildvcs=false -ldflags="-s -w -X main.version=1.2.3" -o repull ./cmd/repull

# Tests
go test ./...
```

The build is reproducible: two builds of the same commit with the same `VERSION` produce the same binary. To verify a published image, build it again and compare:

```bash
docker build --no-cache --build-arg VERSION=1.2.3 -t repull:verify .
id=$(docker create repull:verify) && docker cp "$id":/repull ./repull-verify && docker rm "$id" >/dev/null
sha256sum ./repull-verify   # compare with /repull copied out of the published image the same way
```

CI (`.woodpecker.yml`) runs the tests on every pull request, on `main` and on tags. A push to `main` that passes is tagged as the next patch release when it changes what ships (`cmd/`, `internal/`, `go.mod` or the `Dockerfile`); docs, CI and Renovate config changes are not released. A `v*` tag builds the image from the Dockerfile and publishes it with the binary, and the release notes list the commits since the previous tag (`scripts/release-notes.sh`).

## Docker Images

- **Docker Hub:** `fanuelsen/repull`
- **GitHub:** `ghcr.io/fanuelsen/repull`

`latest` follows the newest release; each release also has its own `<version>` tag. The startup log line (`Repull <version> starting...`) shows the version.

## Requirements

- Docker Engine 24 or newer (API 1.43 or newer; the client negotiates the version)
- Access to the Docker socket

## Contributing

The scope is intentionally minimal: no web UI, no orchestrator support, no plugins. Bug reports and small fixes are welcome as issues and pull requests. Features that widen the scope belong in a fork.

## License

MIT, see [LICENSE](LICENSE).

The Go gopher was designed by Renée French and is licensed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/). The repull logo is derived from it.
