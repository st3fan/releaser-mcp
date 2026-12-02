package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/distribution/reference"
)

type config struct {
	Listen   string
	Database string
	Tokens   map[string][]string // Environment variable name to permitted project IDs.
}

type imageSpec struct {
	Name       string
	Dockerfile string
	Context    string
	BuildArgs  map[string]string `json:"build_args,omitempty"`
}
type project struct {
	Repository string
	Branch     string
	Registry   string
	Images     []imageSpec
}

var projectID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func readConfig(file string, target any) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if !json.Valid(data) {
		return fmt.Errorf("invalid JSON in %s", file)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

func load(dir string) (config, map[string]project, error) {
	var cfg config
	projects := map[string]project{}
	if err := readConfig(filepath.Join(dir, "config.json"), &cfg); err != nil {
		return cfg, nil, err
	}
	if err := readConfig(filepath.Join(dir, "projects.json"), &projects); err != nil {
		return cfg, nil, err
	}
	if cfg.Listen == "" || cfg.Database == "" || len(cfg.Tokens) == 0 {
		return cfg, nil, fmt.Errorf("configure listen, database and tokens")
	}
	for id, p := range projects {
		if !projectID.MatchString(id) || p.Repository == "" || strings.HasPrefix(p.Repository, "-") || p.Branch == "" || len(p.Images) != 1 {
			return cfg, nil, fmt.Errorf("configure a repository, branch and exactly one image for project %q", id)
		}
		if _, err := git("", "check-ref-format", "refs/heads/"+p.Branch); err != nil {
			return cfg, nil, fmt.Errorf("invalid branch for %q", id)
		}
		img := p.Images[0]
		dest := p.Registry + "/" + img.Name
		named, err := reference.ParseNormalizedNamed(dest)
		if err != nil || named.Name() != dest || !reference.IsNameOnly(named) {
			return cfg, nil, fmt.Errorf("invalid fully qualified image repository for %q", id)
		}
		if !filepath.IsLocal(img.Context) || !filepath.IsLocal(img.Dockerfile) {
			return cfg, nil, fmt.Errorf("invalid build paths for %q", id)
		}
		relative, err := filepath.Rel(path.Clean(img.Context), path.Clean(img.Dockerfile))
		if err != nil || !filepath.IsLocal(relative) || relative == "." {
			return cfg, nil, fmt.Errorf("Dockerfile must be inside the context for %q", id)
		}
		for k := range img.BuildArgs {
			if k == "" || strings.Contains(k, "=") {
				return cfg, nil, fmt.Errorf("invalid build argument name")
			}
		}
	}
	seen := map[string]bool{}
	for env, ids := range cfg.Tokens {
		token := os.Getenv(env)
		if len(token) < 32 || seen[token] || len(ids) == 0 {
			return cfg, nil, fmt.Errorf("each token must be unique, at least 32 bytes, and scoped to projects")
		}
		seen[token] = true
		for _, id := range ids {
			if _, ok := projects[id]; !ok {
				return cfg, nil, fmt.Errorf("unknown project in token configuration")
			}
		}
	}
	return cfg, projects, nil
}
