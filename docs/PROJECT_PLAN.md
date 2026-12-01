# release-mcp — Project Plan

## 1. Objective

Build a lightweight, standalone Release Controller that turns source code into versioned Docker images.

The service supports both human-driven and agent-driven release workflows through an MCP server, MCP Apps, a REST API and a standalone web interface.

The primary objective is to provide the shortest possible path from a Git commit to published, versioned Docker images.

## 2. Design principles

- **CI/CD independence.** Do not depend on GitHub Actions, GitLab CI, Jenkins or any other CI/CD platform. A Git forge is the only required source control integration.
- **Speed and efficiency.** Minimize release execution time, infrastructure overhead and unnecessary artifact transfers.
- **Self-contained execution.** The controller directly executes Git and Docker commands.
- **Simplicity.** Prefer conventional tools and straightforward configuration over generalized pipeline engines.
- **Execution offloading.** Release operations execute outside the coding agent's environment.
- **Security boundaries.** Git release permissions and registry credentials remain inaccessible to coding agents.
- **Context efficiency.** Operational complexity and intermediate output stay outside the agent's context.
- **Interactive and automated workflows.** Support optional human confirmation without preventing unattended execution.
- **Separation of concerns.** Deployment is the responsibility of a separate project, `deploy-mcp`.

## 3. Release lifecycle

A release is identified by a project, an exact Git commit and a semantic version.

The release process consists of:

1. Resolve the requested Git reference to an exact commit.
2. Validate the requested version and check for conflicts.
3. Construct an immutable release plan.
4. Optionally present the release plan for human confirmation.
5. Check out the selected commit.
6. Create a local Git version tag.
7. Build Docker images for all configured Dockerfiles.
8. Push the versioned images to the configured registry.
9. Push the Git version tag to the remote repository.
10. Record the release outcome, image digests and execution timings.

Release operations are asynchronous and continue independently of the initiating client.

No external CI/CD pipeline is involved.

## 4. Configuration

Following the same approach as the Preview Controller, configuration is stored in two JSON files.

### config.json

Contains global service configuration:

- HTTP server configuration.
- Working directory.
- Database location.
- Authentication configuration.
- Git credentials.
- Docker registry credentials or credential references.
- Build concurrency settings.

### projects.json

Contains registered projects and their release configuration.

Each project specifies:

- Unique project identifier.
- Git repository URL.
- Default branch.
- Container registry.
- One or more Docker build definitions.

Each Docker build definition specifies:

- Dockerfile path.
- Build context.
- Destination image name.
- Optional build arguments.

A project can produce multiple Docker images as part of a single release. All images share the same semantic version.

### Example projects.json

```json
{
  "masscanr": {
    "repository": "https://github.com/st3fan/masscanr.git",
    "branch": "main",
    "registry": "ghcr.io/st3fan",
    "images": [
      {
        "name": "masscanr-server",
        "dockerfile": "Dockerfile.server",
        "context": "."
      },
      {
        "name": "masscanr-worker",
        "dockerfile": "Dockerfile.worker",
        "context": "."
      }
    ]
  }
}
```

## 5. MCP interface

| Tool | Purpose |
|---|---|
| `release.projects` | List registered projects |
| `release.prepare` | Prepare and initiate a release |
| `release.get` | Retrieve release details and status |
| `release.list` | List releases for a project |
| `release.latest` | Retrieve the latest successful release |
| `release.cancel` | Cancel a pending or queued release |
| `release.logs` | Retrieve release execution output |

### Primary release operation

```python
release.prepare(
    project="masscanr",
    ref="HEAD",
    version="1.4.0",
    confirm=True,
)
```

The Git reference can be a commit SHA or `HEAD`.

`HEAD` refers to the current HEAD of the project's configured default branch on the remote repository.

The reference is resolved immediately, and the exact commit is recorded in the release plan.

Confirmation defaults to enabled. Setting `confirm=False` explicitly requests unattended execution.

MCP responses are concise and structured. Detailed execution output is available on demand.

## 6. Interactive confirmation with MCP Apps

When confirmation is enabled, `release.prepare` returns an MCP App UI that summarizes the proposed release.

The confirmation interface displays:

- Project and repository.
- Source branch and resolved commit.
- Previous release version.
- Proposed semantic version and Git tag.
- Dockerfiles and build contexts.
- Fully qualified destination image names.
- Planned release operations.
- Confirm and Cancel actions.

No Docker builds, Git tag creation or registry publication take place before confirmation.

### UI mockup

```text
┌──────────────────────────────────────────────┐
│ Prepare release                              │
│                                              │
│ masscanr v1.4.0                              │
│                                              │
│ Repository    st3fan/masscanr                 │
│ Branch        main                           │
│ Commit        a8f3c21                        │
│ Previous      v1.3.0                          │
│ Git tag       v1.4.0                          │
│                                              │
│ IMAGES                                       │
│                                              │
│ ghcr.io/st3fan/masscanr-server:1.4.0          │
│ Dockerfile.server                            │
│                                              │
│ ghcr.io/st3fan/masscanr-worker:1.4.0          │
│ Dockerfile.worker                            │
│                                              │
│ RELEASE PLAN                                 │
│                                              │
│ 1. Check out source commit                   │
│ 2. Create local Git tag                      │
│ 3. Build 2 Docker images                     │
│ 4. Push images to registry                   │
│ 5. Push Git tag                              │
│                                              │
│        [ Cancel ]    [ Start release ]        │
└──────────────────────────────────────────────┘
```

Confirmation is associated with a server-side release plan ID. The controller executes the exact plan presented to the user without resolving the source reference again.

After confirmation, the MCP App can display release progress and the final outcome.

Clients without MCP Apps support can use the standalone web interface for confirmation or explicitly request unattended execution.

Formal release approval workflows are out of scope for v1.

## 7. Automated execution

Automated workflows use the same release operation with confirmation disabled.

```python
release.prepare(
    project="masscanr",
    ref="HEAD",
    version="1.4.0",
    confirm=False,
)
```

The controller immediately queues the release and returns a structured response.

```json
{
  "release_id": "rel_42",
  "project": "masscanr",
  "version": "1.4.0",
  "commit": "a8f3c21",
  "status": "queued"
}
```

The initiating agent can continue with other work and query the release status later.

Interactive and automated execution use the same underlying release mechanism.

## 8. Docker image builds

The Release Controller owns the Docker build and publication process.

For every configured Docker build definition, the controller:

- Builds the image from the selected Git commit using `docker build`.
- Tags the image with the requested semantic version.
- Publishes the image using `docker push`.
- Records the resulting registry image digest.

Docker build caches are reused between releases.

Multiple images can be built in parallel, subject to configured concurrency limits.

All images must build successfully before publication begins.

A release is only considered successful when all configured images and the Git version tag have been published successfully.

Partial publication failures must be recorded accurately. Retrying a failed publication should not unnecessarily rebuild images or overwrite conflicting published artifacts.

## 9. Release state

The controller maintains persistent release state.

| State | Description |
|---|---|
| `pending_confirmation` | Waiting for user confirmation |
| `queued` | Ready for execution |
| `building` | Building Docker images |
| `publishing` | Publishing images and Git tag |
| `completed` | Release successfully published |
| `failed` | Release operation failed |
| `cancelled` | Release cancelled |

Each release records:

- Unique release identifier.
- Project.
- Source commit.
- Semantic version.
- Git tag.
- Published image names and digests.
- Current state.
- Creation, start and completion timestamps.
- Build and publication timings.
- Execution logs and failure details.

## 10. Standalone web interface

Provide a minimal web application supporting:

- Registered projects.
- Latest successful release per project.
- Initiating and confirming releases.
- Active release operations.
- Release progress.
- Release history.
- Published image names and digests.
- Execution logs.
- Release performance metrics.

Humans can use the Release Controller without an AI agent or MCP client.

## 11. Security

- Authenticate human and agent clients.
- Scope access to registered projects.
- Keep Git and registry credentials outside the coding agent's environment.
- Keep trusted project configuration outside the coding agent's writable environment.
- Bind confirmation to an immutable release plan.
- Prevent accidental replacement of existing releases.
- Do not expose arbitrary shell execution through MCP.
- Do not expose privileged credentials to repository-controlled Docker builds.
- Record release requests, confirmations and execution outcomes.

Optional confirmation is a usability feature, not a formal authorization boundary.

The Release Controller has no access to production deployment infrastructure.

## 12. Performance

Release speed is a primary product feature.

The controller should:

- Reuse local Git repositories.
- Reuse Docker build caches.
- Build multiple images concurrently where practical.
- Avoid unnecessary artifact transfers.
- Publish images directly to the destination registry.
- Avoid rebuilding images during publication retries.
- Keep the release process independent of external CI/CD queues and runners.

Record individual build times, image publication times and total release execution time.

## 13. Technology stack

- Go
- SQLite
- Server-rendered HTML and HTMX
- REST API
- MCP over Streamable HTTP
- MCP Apps for interactive confirmation
- Git CLI
- Docker CLI
- JSON configuration files
- Docker Compose for service hosting

## 14. Integration with the SDLC

The SDLC skill can initiate a release after changes have been merged into the default branch.

The Release Controller independently builds and publishes versioned Docker images.

Published images can subsequently be consumed by `deploy-mcp`, using immutable image digests where possible.

The two services do not require a direct dependency on each other.

The Preview Controller remains independent of the release process and continues to optimize for fast development feedback.

## 15. MVP scope

- JSON-based global and project configuration.
- Git forge-independent repository access.
- Explicit semantic version selection.
- Git tag creation and publication.
- Multiple Dockerfiles per project.
- Local Docker image builds.
- Docker registry publication.
- Optional MCP App confirmation.
- Unattended execution.
- Persistent release state and history.
- Execution logs and performance metrics.
- MCP, REST and standalone web interfaces.

## 16. Future enhancements

- Formal human approval workflows.
- Release notes generation.
- Git forge release objects.
- Artifact signing.
- SBOM generation.
- Build provenance and attestations.
- Release notifications and webhooks.
- Additional artifact formats.
- Multi-platform image builds.
- Remote build workers.

## 17. Non-goals

- Dependency on external CI/CD platforms.
- General-purpose pipeline orchestration.
- Deployment and environment management.
- Preview environment management.
- Formal approval workflows in v1.
- Non-Docker artifact formats in v1.
- Distributed build infrastructure.
- Git forge or container registry hosting.

