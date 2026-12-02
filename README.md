# releaser-mcp
Releaser MCP

## Run the release controller

The REST API prepares a release from an exact Git commit. Confirmation queues the stored plan. A single worker builds every configured image, publishes and verifies each digest, then pushes the Git tag. SQLite stores plans, results and per-image timings. Set `build_concurrency` in config.json to limit simultaneous image builds within a release (default 1).

From the repository root:

```sh
mkdir -p local/config local/auth/.docker
cp config/*.json local/config/
cp .env.example .env
chmod 600 .env
```

Set `RELEASE_API_TOKEN` in `.env` to a random secret (for example, generate one with `openssl rand -hex 32`). Edit the **local** JSON files with your registered project, repository, branch, registry namespace and Dockerfile. Each token entry in config.json names an environment variable and lists the projects that credential can access. The example Compose service passes one token. Keep operator-specific paths and ports in `.env`.

For a GitHub repository, set `github_pat` inside that project's entry in the local `projects.json`. Use the canonical HTTPS repository URL and a fine-grained PAT scoped to that repository with **Contents: Read and write**. Keep the credential-bearing file owner-readable only (`chmod 600 local/config/projects.json`). The controller uses the PAT for Git reads and uses the GitHub API to create and verify a lightweight tag at the pinned commit after all image pushes succeed. Stored plans omit the token value. Restart the controller after editing the file. Projects without the field retain their existing Git transport for tags. For registry authentication, set `REGISTRY_URL` (for Docker Hub, `https://docker.io`), `REGISTRY_USERNAME` and `REGISTRY_PASSWORD` in the local `.env`. Use a write-enabled PAT as the Docker Hub password. Set the project’s `registry` to `docker.io/YOUR_DOCKER_ID` and the image’s `name` to the repository name. The controller authenticates registry lookups and pushes automatically. Projects on other registries can use a Docker CLI `.docker/config.json` in the auth directory. Use service credentials limited to the intended destinations and restrict file permissions. The controller mounts this directory read-only. Docker builds use an empty credential directory and receive a Git archive of the configured source context. Build arguments are for non-secret values. The Dockerfile must reside within that context.

Run on a trusted release host with a dedicated Docker daemon. Socket access grants the controller control of that daemon. Configure immutable version tags on the destination registry when there are other writers. The controller checks for existing tags before pushing, but only the registry can enforce immutability across concurrent writers.

```sh
docker compose up -d --build
```

With `RELEASE_API_TOKEN` exported locally, prepare a release at the default loopback endpoint:

```sh
curl --fail-with-body http://127.0.0.1:8080/projects/demo/releases \
  -H "Authorization: Bearer $RELEASE_API_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"ref":"HEAD","version":"1.0.0"}'
```

The default response is HTTP 201 with status `pending_confirmation` and a `Location` header. Review the pinned commit, version, tag and each image’s build context, Dockerfile and destination. To execute that exact plan, POST to its confirmation endpoint using the ID from the response:

```sh
curl --fail-with-body -X POST -H "Authorization: Bearer $RELEASE_API_TOKEN" \
  "http://127.0.0.1:8080/projects/demo/releases/$RELEASE_ID/confirm"
```

Confirmation returns HTTP 202. To queue directly, set `"confirm": false` in the original request. A project/version pair is reserved when created, including after cancellation. Duplicate requests and invalid state transitions return 409. HEAD resolves against the configured remote branch. A full commit SHA is also accepted.

| Method | Path | Result |
| --- | --- | --- |
| GET | `/projects` | Project IDs accessible with the caller’s token |
| GET | `/projects/{project}/releases` | Release history, newest request first |
| GET | `/projects/{project}/releases/latest` | Most recently completed successful release, or 404 |
| GET | `/projects/{project}/releases/{id}` | Plan, state, timestamps and per-image results |
| POST | `/projects/{project}/releases/{id}/cancel` | Cancel a pending or queued release |

Use the same project-scoped bearer token for all calls. New release records contain an `images` array. Single-image releases retain the top-level `image` and `digest` fields. Historical records retain their original format. Pending plans survive restarts and queued jobs resume. Interrupted publication requires inspecting the remote registry and Git tag before recovery.

## Connect an MCP client

Choose **Streamable HTTP** in your MCP client. Use `http://127.0.0.1:8080/mcp` locally, or append `/mcp` to the HTTPS URL of your Funnel. For Funnel, set `MCP_PUBLIC_HOST` in the controller's local `.env` to the exact public hostname (no scheme or path) and recreate the stack with `./scripts/dev.sh`. This permits the loopback proxy to forward that Host header.

Development defaults to anonymous MCP access. With `MCP_BEARER_TOKEN` empty or unset, omit the Authorization header. All seven tools operate on registered projects. If Funnel is enabled, anyone who can reach the public endpoint can queue releases. To require authentication, set `MCP_BEARER_TOKEN` in the controller’s local `.env`, recreate the controller, and send `Authorization: Bearer <MCP_BEARER_TOKEN>` on every MCP request. REST uses its separately configured project-scoped tokens. Connect, discover tools, then try `release.projects` with `{}` to check access.

| Tool | Arguments | Result |
| --- | --- | --- |
| `release.projects` | None | Accessible project IDs in `projects` |
| `release.prepare` | `project`, `ref`, `version`, optional `confirm` | Stored plan with release ID, pinned commit, destinations and state |
| `release.get` | `project`, `id` | Release details and progress |
| `release.list` | `project` | History in `releases`, newest request first |
| `release.latest` | `project` | Latest successful release |
| `release.confirm` | `project`, `id` | Queue the exact pending plan after approval |
| `release.cancel` | `project`, `id` | Updated release after cancellation |

For example, call `release.prepare` with `{"project":"demo","ref":"HEAD","version":"1.0.0"}` and an unused version. This reserves the version and returns a plan awaiting confirmation. In the same chat, say “I confirm that release.” The client can call `release.confirm` with the project and the ID already returned by `release.prepare`. Use `release.get` to follow its progress, or `release.cancel` to cancel a pending plan. Explicitly setting `confirm` to `false` requests immediate unattended publication.

## Review a release

In an MCP Apps host, ask Releaser to prepare a release. Review the pinned commit, version change, and image destinations on the card. **Start release** queues that plan. **Cancel** cancels it. The card refreshes during publication and displays the image digests or failure when the worker finishes. Clients that present text can still confirm by release ID.

For the standalone interface, open `/` on the controller (locally, `http://127.0.0.1:8080/` with the default port). In the browser sign-in prompt, enter `operator` as the username and your project-scoped REST API token as the password. The home page lists your projects and their release history. Enter a version and choose **Prepare release** to open the same review card. In either interface the previous version comes from the project's latest successful release at preparation time.

The Go binary embeds the widget, HTMX, and styles. After editing the widget source or changing frontend dependencies, rebuild the checked-in assets with `cd ui && npm ci && npm run build`.

## Test via Tailscale Funnel

The optional development overlay exposes the controller API over public HTTPS. Enable MagicDNS and HTTPS for the tailnet and permit Funnel on the testing node. Set `TS_AUTHKEY` and `TS_HOSTNAME` in the local `.env`. Only the sidecar receives these variables. Its named volume preserves node identity across restarts. [Tailscale Funnel requirements](https://tailscale.com/docs/features/tailscale-funnel)

```sh
./scripts/dev.sh
```

Logs stream in the foreground. To follow controller activity separately, run `docker compose logs -f controller`. Look for `controller starting` after a rebuild. Ask Releaser to list projects to see `tool="release.projects"` without starting a release. A failed release logs its ID, project, tag and pinned commit. The preceding remote error identifies the Git, GitHub API or registry operation and its diagnostic. GitHub API errors include the request ID when available. Press Ctrl+C to stop the stack. To check the Funnel URL while it runs, use a second terminal.

```sh
docker compose -f docker-compose.yaml -f docker-compose.dev.yaml exec tailscale tailscale funnel status
```

Use the HTTPS URL printed by the status command with the same REST paths and bearer token. Stop public access with `docker compose -f docker-compose.yaml -f docker-compose.dev.yaml stop tailscale`. Keep that output, rendered Compose configuration, local credentials and tailnet identifiers private.

## Disposable smoke test

On Linux with Python 3, Git, Docker and Compose, run `python3 tests/smoke.py`. It starts a temporary loopback registry and bare Git repository, confirms a two-image release after the branch advances, checks both digests, and verifies that a subsequent build failure publishes nothing. It also exercises cancellation, authorization, history and restart persistence. It uses generated test credentials and runs independently of the development Funnel.
