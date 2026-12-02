package main

import (
	"context"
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
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := command(ctx, dir, "git", args...)
	var token, basic string
	if p.GitHubPAT != nil {
		if _, _, err := githubRepository(p.Repository); err != nil {
			return "", err
		}
		token = string(*p.GitHubPAT)
		basic = basicCredential("x-access-token", token)
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=http."+p.Repository+".extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+basic, "GIT_CONFIG_KEY_1=http.followRedirects", "GIT_CONFIG_VALUE_1=false")
	}
	out, err := cmd.Output()
	if err != nil {
		if args[0] == "push" && len(out) > 0 {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		logRemoteError("git "+args[0], p.Repository, err, token, basic)
	}
	return strings.TrimSpace(string(out)), err
}

func (p project) publishGitHubTag(ctx context.Context, client *github.Client, tag, sha string) error {
	owner, repo, err := githubRepository(p.Repository)
	if err != nil {
		return err
	}
	ref := "refs/tags/" + tag
	_, response, err := client.Git.CreateRef(ctx, owner, repo, github.CreateRef{Ref: ref, SHA: sha})
	if err != nil {
		return p.tagAPIError("creation", ref, response, err)
	}
	observed, response, err := client.Git.GetRef(ctx, owner, repo, "tags/"+tag)
	if err != nil {
		return p.tagAPIError("verification", ref, response, err)
	}
	if observed.GetRef() != ref || observed.GetObject().GetType() != "commit" || observed.GetObject().GetSHA() != sha {
		logRemoteError("github tag verification", p.Repository+" "+ref, fmt.Errorf("expected commit %s, observed ref=%q type=%q sha=%q", sha, observed.GetRef(), observed.GetObject().GetType(), observed.GetObject().GetSHA()), string(*p.GitHubPAT))
		return errors.New("published images but GitHub tag does not match the release commit")
	}
	return nil
}

func (p project) tagAPIError(operation, ref string, response *github.Response, cause error) error {
	target := p.Repository + " " + ref
	if response != nil {
		target += fmt.Sprintf(" HTTP %d request_id=%s", response.StatusCode, response.Header.Get("X-GitHub-Request-Id"))
	}
	logRemoteError("github tag "+operation, target, cause, string(*p.GitHubPAT))
	if response != nil {
		return fmt.Errorf("published images but GitHub tag %s failed (HTTP %d)", operation, response.StatusCode)
	}
	return fmt.Errorf("published images but GitHub tag %s failed", operation)
}
