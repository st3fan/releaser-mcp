package main

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type tokenTransport string

func (t tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+string(t))
	return http.DefaultTransport.RoundTrip(req)
}

func TestMCPClient(t *testing.T) {
	s := service{scopes: map[[32]byte][]string{sha256.Sum256([]byte("first")): {"demo"}, sha256.Sum256([]byte("second")): {"other"}}}
	httpServer := httptest.NewServer(s.mcpHandler("proxy.example.invalid"))
	defer httpServer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, tc := range []struct{ token, project, denied string }{{"first", "demo", "other"}, {"second", "other", "demo"}} {
		client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL + "/mcp", HTTPClient: &http.Client{Transport: tokenTransport(tc.token)}, DisableStandaloneSSE: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		tools, err := session.ListTools(ctx, nil)
		if err != nil || len(tools.Tools) != 6 {
			t.Fatalf("tools: %v, %v", tools, err)
		}
		projects, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "release.projects", Arguments: map[string]any{}})
		if err != nil || projects.IsError {
			t.Fatalf("projects: %v, %v", projects, err)
		}
		got := projects.StructuredContent.(map[string]any)["projects"].([]any)
		if len(got) != 1 || got[0] != tc.project {
			t.Fatalf("unexpected projects: %v", got)
		}
		denied, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "release.list", Arguments: map[string]any{"project": tc.denied}})
		if err != nil || !denied.IsError {
			t.Fatalf("scope: %v, %v", denied, err)
		}
		session.Close()
	}
	for _, tc := range []struct {
		host, origin, token string
		status              int
	}{
		{"proxy.example.invalid", "", "", 401},
		{"proxy.example.invalid", "https://unrelated.example", "first", 403},
		{"unrelated.example", "", "first", 403},
		{"proxy.example.invalid", "", "first", 405}, // authenticated stateless GET reaches the SDK
	} {
		req, _ := http.NewRequestWithContext(ctx, "GET", httpServer.URL+"/mcp", nil)
		req.Host = tc.host
		if tc.origin != "" {
			req.Method = "POST"
			req.Header.Set("Origin", tc.origin)
		}
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.status {
			t.Fatalf("host %s origin %s: got %d, want %d", tc.host, tc.origin, res.StatusCode, tc.status)
		}
	}
}
