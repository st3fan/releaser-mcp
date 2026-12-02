# Technology

## Service and state

Build the Release Controller in Go. Store release plans, status, image digests, execution logs, and timings in SQLite. The controller owns asynchronous execution so a release can continue after its initiating client disconnects.

## Interfaces

Expose the controller through MCP over Streamable HTTP and a REST API. Use MCP Apps for interactive confirmation and server-rendered HTML with HTMX for the standalone web interface. Interactive and unattended requests use the same release mechanism.

## Release execution

Invoke the Git CLI and Docker CLI directly so releases run independently of external CI/CD platforms. Resolve the requested reference to an exact commit when preparing the immutable release plan. Build all configured images before publishing any of them. Push the versioned images to the configured registry, then publish the Git version tag. For GitHub projects configured with a PAT, create and verify the lightweight tag using the GitHub REST API through go-github.

## Hosting and distribution

Host the controller with Docker Compose. The distribution channel for the controller's own image is undecided. Deployment of released images belongs to the separate deploy-mcp project.

## Configuration and security

Use config.json for global service settings and projects.json for registered repositories and their image build definitions. REST authenticates callers with project-scoped credentials. MCP exposes registered projects and accepts anonymous clients when MCP_BEARER_TOKEN is empty, the development default. Setting the token requires bearer authentication on every MCP request. Keep trusted configuration outside the coding agent's writable environment. Isolate Git release and registry credentials from coding agents and repository-controlled builds. Bind interactive confirmation to the immutable release plan.
