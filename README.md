# releaser-mcp
Releaser MCP

## Run the single-image controller

The controller accepts an explicit unattended release via REST, builds one image from a pinned commit, pushes it, verifies the registry digest, then pushes and verifies the Git tag. A SQLite volume stores queued jobs and results. One worker executes releases in submission order.

From the repository root:

```sh
mkdir -p local/config local/auth/.docker
cp config/*.json local/config/
cp .env.example .env
chmod 600 .env
```

Set `RELEASE_API_TOKEN` in `.env` to a random secret (for example, generate one with `openssl rand -hex 32`). Edit the **local** JSON files with your registered project, repository, branch, registry namespace and Dockerfile. Each token entry in config.json names an environment variable and lists the projects that credential can access. The example Compose service passes one token. Keep operator-specific paths and ports in `.env`.

For authenticated Git over HTTPS, put a machine-scoped `.netrc` in the directory selected by `RELEASE_AUTH_DIR`. For registry authentication, set `REGISTRY_URL` (for Docker Hub, `https://docker.io`), `REGISTRY_USERNAME` and `REGISTRY_PASSWORD` in the local `.env`. Use a write-enabled PAT as the Docker Hub password. Set the project’s `registry` to `docker.io/YOUR_DOCKER_ID` and the image’s `name` to the repository name. The controller authenticates registry lookups and pushes automatically. Projects on other registries can use a Docker CLI `.docker/config.json` in the auth directory. Use service credentials limited to the intended destinations and restrict file permissions. The controller mounts this directory read-only. Docker builds use an empty credential directory and receive a Git archive of the configured source context. Build arguments are for non-secret values. The Dockerfile must reside within that context.

Run on a trusted release host with a dedicated Docker daemon. Socket access grants the controller control of that daemon. Configure immutable version tags on the destination registry when there are other writers. The controller checks for existing tags before pushing, but only the registry can enforce immutability across concurrent writers.

```sh
docker compose up -d --build
```

With `RELEASE_API_TOKEN` exported locally, submit a release to the default loopback endpoint:

```sh
curl --fail-with-body http://127.0.0.1:8080/projects/demo/releases \
  -H "Authorization: Bearer $RELEASE_API_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"ref":"HEAD","version":"1.0.0","confirm":false}'
```

A successful submission returns HTTP 202 and a `Location` header. GET that path using the same bearer token for status, commit, timestamps, image digest and failure stage. A duplicate project/version returns 409. HEAD resolves against the configured remote branch. A full commit SHA is also accepted. Use semantic versions that fit Docker tag syntax. Queued jobs resume after restart. Interrupted publication requires inspecting the remote registry and Git tag before recovery.

## Test via Tailscale Funnel

The optional development overlay exposes the controller API over public HTTPS. Enable MagicDNS and HTTPS for the tailnet and permit Funnel on the testing node. Set `TS_AUTHKEY` and `TS_HOSTNAME` in the local `.env`. Only the sidecar receives these variables. Its named volume preserves node identity across restarts. [Tailscale Funnel requirements](https://tailscale.com/docs/features/tailscale-funnel)

```sh
./scripts/dev.sh
```

Logs stream in the foreground. Press Ctrl+C to stop the stack. To check the Funnel URL while it runs, use a second terminal.

```sh
docker compose -f docker-compose.yaml -f docker-compose.dev.yaml exec tailscale tailscale funnel status
```

Use the HTTPS URL printed by the status command with the same REST paths and bearer token. Stop public access with `docker compose -f docker-compose.yaml -f docker-compose.dev.yaml stop tailscale`. Keep that output, rendered Compose configuration, local credentials and tailnet identifiers private.

## Disposable smoke test

On Linux with Python 3, Git, Docker and Compose, run `python3 tests/smoke.py`. It starts a temporary loopback registry and bare Git repository, exercises an unattended release, checks its published contents, and verifies persistence after restarting the controller. It uses generated test credentials and runs independently of the development Funnel.
