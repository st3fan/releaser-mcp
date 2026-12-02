package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
)

var githubPath = regexp.MustCompile(`^/([A-Za-z0-9-]+)/([A-Za-z0-9_.-]+)/?$`)

// Accept canonical HTTPS GitHub URLs only. Repository config selects the
// owner and repo, never the API destination to which the PAT is sent.
func githubRepository(repository string) (string, string, error) {
	u, err := url.Parse(repository)
	invalid := errors.New("github_pat requires an HTTPS github.com owner/repository URL")
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", invalid
	}
	parts := githubPath.FindStringSubmatch(u.EscapedPath())
	if len(parts) != 3 {
		return "", "", invalid
	}
	repo := strings.TrimSuffix(parts[2], ".git")
	if repo == "" || repo == "." || repo == ".." {
		return "", "", invalid
	}
	return parts[1], repo, nil
}

func (p project) checkGitHubPAT() error {
	if p.GitHubPAT != nil && strings.TrimSpace(string(*p.GitHubPAT)) == "" {
		return errors.New("set this project's github_pat in projects.json")
	}
	return nil
}

// Private repositories need the same credential for the Git transport's read
// operations. Only this child receives it; argv and the remote URL stay clean.
func (p project) remoteGit(dir string, args ...string) (string, error) {
	if p.GitHubPAT == nil {
		return git(dir, args...)
	}
	if _, _, err := githubRepository(p.Repository); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := command(ctx, dir, "git", args...)
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + string(*p.GitHubPAT)))
	cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=http."+p.Repository+".extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+basic, "GIT_CONFIG_KEY_1=http.followRedirects", "GIT_CONFIG_VALUE_1=false")
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func publishGitHubTag(ctx context.Context, client *github.Client, repository, tag, sha string) error {
	owner, repo, err := githubRepository(repository)
	if err != nil {
		return err
	}
	ref := "refs/tags/" + tag
	_, response, err := client.Git.CreateRef(ctx, owner, repo, github.CreateRef{Ref: ref, SHA: sha})
	if err != nil {
		return tagAPIError("creation", response)
	}
	observed, response, err := client.Git.GetRef(ctx, owner, repo, "tags/"+tag)
	if err != nil {
		return tagAPIError("verification", response)
	}
	if observed.GetRef() != ref || observed.GetObject().GetType() != "commit" || observed.GetObject().GetSHA() != sha {
		return errors.New("published images but GitHub tag does not match the release commit")
	}
	return nil
}

func tagAPIError(operation string, response *github.Response) error {
	if response != nil {
		return fmt.Errorf("published images but GitHub tag %s failed (HTTP %d)", operation, response.StatusCode)
	}
	return fmt.Errorf("published images but GitHub tag %s failed", operation)
}
