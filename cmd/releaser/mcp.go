package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type projectInput struct {
	Project string `json:"project" jsonschema:"Registered project ID from release.projects."`
}

func (in projectInput) projectID() string { return in.Project }

type releaseInput struct {
	projectInput
	ID string `json:"id" jsonschema:"Release ID returned by release.prepare."`
}
type prepareInput struct {
	projectInput
	prepareArgs
}

func addProjectTool[In interface{ projectID() string }](s *service, server *mcp.Server, tool *mcp.Tool, call func(context.Context, In) (any, error)) {
	review := slices.Contains([]string{"release.prepare", "release.get", "release.confirm", "release.cancel"}, tool.Name)
	if review {
		tool.Meta = mcp.Meta{"ui": map[string]any{"resourceUri": reviewURI}, "ui/resourceUri": reviewURI}
	}
	mcp.AddTool(server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		log.Printf("mcp tool=%q", tool.Name)
		if _, ok := s.projects[in.projectID()]; !ok {
			return nil, nil, errors.New("unknown project")
		}
		result, err := call(ctx, in)
		if err == nil && review {
			rendered, renderErr := s.reviewResult(ctx, result)
			if renderErr == nil {
				return rendered, result, nil
			}
			// A rendering failure must not turn an accepted confirmation into a failed tool call.
			log.Printf("could not render release review for %q: %v", tool.Name, renderErr)
		}
		return nil, result, err
	})
}

func (s *service) mcpHandler(publicHost, bearerToken string) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "releaser-mcp", Version: "1"}, nil)
	registerReview(server)
	mcp.AddTool(server, &mcp.Tool{Name: "release.projects", Description: "List projects accessible to the caller."},
		func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			log.Printf("mcp tool=%q", "release.projects")
			return nil, map[string]any{"projects": slices.Sorted(maps.Keys(s.projects))}, nil
		})
	addProjectTool(s, server, &mcp.Tool{Name: "release.prepare", Description: "Prepare a pinned release for review. By default it awaits explicit approval and release.confirm. Explicit confirm=false queues a build, registry push and Git tag push."},
		func(ctx context.Context, in prepareInput) (any, error) {
			return s.prepareRelease(ctx, in.Project, in.prepareArgs)
		})
	addProjectTool(s, server, &mcp.Tool{Name: "release.get", Description: "Get a release plan, status, image digests and timings."},
		func(ctx context.Context, in releaseInput) (any, error) { return s.getRelease(ctx, in.Project, in.ID) })
	addProjectTool(s, server, &mcp.Tool{Name: "release.list", Description: "List release history for a project, newest request first."},
		func(ctx context.Context, in projectInput) (any, error) {
			releases, err := s.releaseHistory(ctx, in.Project)
			return map[string]any{"releases": releases}, err
		})
	addProjectTool(s, server, &mcp.Tool{Name: "release.latest", Description: "Get a project's most recently completed successful release."},
		func(ctx context.Context, in projectInput) (any, error) { return s.latestRelease(ctx, in.Project) })
	addProjectTool(s, server, &mcp.Tool{Name: "release.confirm", Description: "After explicit user approval, queue the existing pending release by project and ID. Use the ID of the reviewed plan, or find it with release.list. Executes its pinned commit and publishes its images and Git tag."},
		func(ctx context.Context, in releaseInput) (any, error) {
			return s.transition(ctx, in.Project, in.ID, "queued")
		})
	addProjectTool(s, server, &mcp.Tool{Name: "release.cancel", Description: "Cancel a pending or queued release using its stored release ID."},
		func(ctx context.Context, in releaseInput) (any, error) {
			return s.transition(ctx, in.Project, in.ID, "cancelled")
		})

	getServer := func(*http.Request) *mcp.Server { return server }
	opts := mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}
	local := mcp.NewStreamableHTTPHandler(getServer, &opts)
	// A loopback reverse proxy may preserve the public Host header. Permit only
	// the configured authority on that path; keep the SDK's checks elsewhere.
	proxyOpts := opts
	proxyOpts.DisableLocalhostProtection = true
	proxy := mcp.NewStreamableHTTPHandler(getServer, &proxyOpts)
	protected := http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if publicHost != "" && strings.EqualFold(r.Host, publicHost) {
			proxy.ServeHTTP(w, r)
			return
		}
		local.ServeHTTP(w, r)
	}))
	if bearerToken == "" {
		return protected
	}
	expected := sha256.Sum256([]byte(bearerToken))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		actual := sha256.Sum256([]byte(token))
		if !ok || !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(expected[:], actual[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "MCP bearer token required", http.StatusUnauthorized)
			return
		}
		protected.ServeHTTP(w, r)
	})
}
