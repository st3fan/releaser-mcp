package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"

	"strings"
	"testing"

	"github.com/google/go-github/v93/github"
)

func TestGitHubTagAPI(t *testing.T) {
	const sha = "1234567890123456789012345678901234567890"
	for _, tc := range []struct {
		name     string
		post     int
		observed string
		wantErr  bool
	}{
		{"created", 201, sha, false}, {"wrong commit", 201, "different", true}, {"existing tag", 422, "", true}, {"no permission", 403, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method)
				if r.Header.Get("Authorization") != "Bearer fixture" {
					t.Error("missing project credential")
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case "POST":
					if r.URL.Path != "/repos/example/demo/git/refs" {
						t.Errorf("create path %s", r.URL.Path)
					}
					var payload github.CreateRef
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Ref != "refs/tags/v1.0.0" || payload.SHA != sha {
						t.Error("incorrect ref or commit")
					}
					w.Header().Set("X-GitHub-Request-Id", "test-id")
					w.WriteHeader(tc.post)
					fmt.Fprint(w, `{"message":"repository rule rejected fixture"}`)
				case "GET":
					if r.URL.Path != "/repos/example/demo/git/ref/tags/v1.0.0" {
						t.Errorf("verify path %s", r.URL.Path)
					}
					fmt.Fprintf(w, `{"ref":"refs/tags/v1.0.0","object":{"type":"commit","sha":%q}}`, tc.observed)
				default:
					t.Error("unexpected operation")
				}
			}))
			defer srv.Close()
			base := srv.URL + "/"
			client, err := github.NewClient(github.WithURLs(&base, nil), github.WithAuthToken("fixture"))
			if err != nil {
				t.Fatal(err)
			}
			token := githubPAT("fixture")
			p := project{Repository: "https://github.com/example/demo.git", GitHubPAT: &token}
			err = p.publishGitHubTag(t.Context(), client, "v1.0.0", sha)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error %v", err)
			}
			if tc.post != 201 {
				for _, want := range []string{"github tag creation", "test-id", "repository rule rejected", fmt.Sprint(tc.post), "refs/tags/v1.0.0"} {
					if !strings.Contains(logs.String(), want) {
						t.Errorf("missing log detail %q", want)
					}
				}
				if strings.Contains(logs.String(), "fixture") {
					t.Error("credential appeared in log")
				}
			}
			if tc.post != 201 && len(calls) != 1 {
				t.Fatal("attempted further calls after failed creation")
			}
		})
	}
}

func TestProjectPlanExcludesGitHubPAT(t *testing.T) {
	var p project
	if err := json.Unmarshal([]byte(`{"repository":"https://github.com/example/demo","github_pat":"private-fixture-token"}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.GitHubPAT == nil || string(*p.GitHubPAT) != "private-fixture-token" {
		t.Fatal("missing token")
	}
	plan, err := json.Marshal(p)
	if err != nil || strings.Contains(string(plan), "private-fixture-token") {
		t.Fatal("credential serialized")
	}
	var restored project
	if err := json.Unmarshal(plan, &restored); err != nil || restored.checkGitHubPAT() == nil {
		t.Fatal("stored plan must require credential rehydration")
	}
	for _, bad := range []string{"https://github.com.example.org/example/demo", "https://github.com@other.example/example/demo", "https://github.com/example/..", "http://github.com/example/demo"} {
		if _, _, err := githubRepository(bad); err == nil {
			t.Fatal("accepted an invalid GitHub repository")
		}
	}
}
