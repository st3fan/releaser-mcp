package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-github/v93/github"
	"golang.org/x/sync/errgroup"
)

func command(ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=file:https:ssh"}
	return cmd
}

func git(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := command(ctx, dir, "git", args...).Output()
	return strings.TrimSpace(string(out)), err
}

func (c registryCredentials) registryDigest(ref name.Tag) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	desc, err := remote.Head(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(c))
	var response *transport.Error
	if errors.As(err, &response) && response.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if err != nil {
		c.logError("registry manifest HEAD", ref, err)
		return "", errors.New("registry lookup failed")
	}
	return desc.Digest.String(), nil
}

var pushedDigest = regexp.MustCompile(`digest: (sha256:[0-9a-f]{64})`)

func (s *service) execute(job *release, p project) error {
	dir, err := os.MkdirTemp("", "release-*")
	if err != nil {
		return errors.New("could not allocate workspace")
	}
	defer os.RemoveAll(dir)
	if err := p.checkGitHubPAT(); err != nil {
		return err
	}
	if err := p.fetchCommit(dir, job.Commit); err != nil {
		return err
	}
	tagRef := "refs/tags/" + job.Tag
	if err = s.checkDestinations(job, p); err != nil {
		return err
	}
	if _, err = git(dir, "tag", job.Tag, job.Commit); err != nil {
		return errors.New("could not create local tag")
	}

	var builds errgroup.Group
	builds.SetLimit(s.buildConcurrency)
	for i, img := range p.Images {
		builds.Go(func() error {
			result := &job.Images[i]
			start := time.Now()
			err := buildImage(dir, job.Commit, result.Destination, img)
			elapsed := time.Since(start).Milliseconds()
			result.BuildMillis = &elapsed
			if err != nil {
				return fmt.Errorf("%s: %w", result.Destination, err)
			}
			return nil
		})
	}
	if err = builds.Wait(); err != nil {
		return err
	}
	job.Status = "publishing"
	if err = s.save(*job); err != nil {
		return errors.New("could not persist build outcome")
	}
	for i := range job.Images {
		img := &job.Images[i]
		start := time.Now()
		log.Printf("release publishing image id=%q image=%q", job.ID, img.Destination)
		digest, err := s.publishImage(dir, img.Destination)
		elapsed := time.Since(start).Milliseconds()
		img.PublishMillis = &elapsed
		img.Digest = digest
		if len(job.Images) == 1 {
			job.Digest = digest
		}
		if saveErr := s.save(*job); saveErr != nil {
			return errors.New("could not persist publication outcome")
		}
		if err != nil {
			return fmt.Errorf("%s: %w", img.Destination, err)
		}
	}
	if p.GitHubPAT != nil {
		log.Printf("release publishing tag id=%q tag=%q via=github-api", job.ID, job.Tag)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		client, err := github.NewClient(github.WithAuthToken(string(*p.GitHubPAT)))
		if err != nil {
			return errors.New("could not initialize GitHub client")
		}
		return p.publishGitHubTag(ctx, client, job.Tag, job.Commit)
	}
	log.Printf("release publishing tag id=%q tag=%q via=git-push", job.ID, job.Tag)
	if _, err = p.remoteGit(dir, "push", "--porcelain", p.Repository, tagRef+":"+tagRef); err != nil {
		return errors.New("image published but Git tag push failed")
	}
	out, err := p.remoteGit(dir, "ls-remote", "--refs", p.Repository, tagRef)
	fields := strings.Fields(out)
	if err != nil || len(fields) != 2 || fields[0] != job.Commit {
		if err == nil {
			logRemoteError("git tag verification", p.Repository, fmt.Errorf("expected %s at %s, observed %q", job.Commit, tagRef, out))
		}
		return errors.New("remote Git tag could not be verified")
	}
	return nil
}

func (p project) fetchCommit(dir, commit string) error {
	if _, err := git(dir, "init", "--bare", "--quiet"); err != nil {
		return errors.New("could not initialize workspace")
	}
	if _, err := p.remoteGit(dir, "fetch", "--quiet", "--no-tags", "--depth=1", p.Repository, commit); err != nil {
		return errors.New("could not fetch commit")
	}
	fetched, err := git(dir, "rev-parse", "FETCH_HEAD^{commit}")
	if err != nil || fetched != commit {
		return errors.New("fetched commit mismatch")
	}
	return nil
}

var errConflict = errors.New("release conflict")

func (s *service) checkDestinations(job *release, p project) error {
	out, err := p.remoteGit("", "ls-remote", "--refs", p.Repository, "refs/tags/"+job.Tag)
	if err != nil {
		return errors.New("could not check Git tag")
	}
	if out != "" {
		logRemoteError("git tag availability", p.Repository, fmt.Errorf("tag %s already exists", job.Tag))
		return fmt.Errorf("%w: Git tag already exists", errConflict)
	}
	for _, image := range job.Images {
		if _, err := s.availableImage(image.Destination); err != nil {
			return err
		}
	}
	return nil
}

func (s *service) availableImage(destination string) (name.Tag, error) {
	ref, err := name.NewTag(destination)
	if err != nil {
		return ref, errors.New("invalid image reference")
	}
	digest, err := s.registry.registryDigest(ref)
	if err != nil {
		return ref, err
	}
	if digest != "" {
		s.registry.logError("registry tag availability", ref, fmt.Errorf("tag already exists at digest %s", digest))
		return ref, fmt.Errorf("%w: %s already exists", errConflict, destination)
	}
	return ref, nil
}

func (s *service) publishImage(dir, destination string) (string, error) {
	ref, err := s.availableImage(destination)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	args, err := s.registry.pushConfig(dir, ref)
	if err != nil {
		s.registry.logError("registry configure push", ref, err)
		return "", errors.New("could not configure registry authentication")
	}
	push := command(ctx, dir, "docker", append(args, "push", destination)...)
	var stderr stderrTail
	push.Stderr = &stderr
	output, err := push.StdoutPipe()
	if err != nil {
		s.registry.logError("docker push", ref, err)
		return "", errors.New("could not read publication output")
	}
	if err = push.Start(); err != nil {
		s.registry.logError("docker push", ref, err)
		return "", errors.New("could not start image push")
	}
	var stdout stderrTail
	digest, readErr := readPushDigest(io.TeeReader(output, &stdout))
	if err = push.Wait(); err != nil || readErr != nil || digest == "" {
		cause := errors.Join(err, readErr)
		if cause == nil {
			cause = errors.New("missing digest in push output")
		}
		detail := strings.TrimSpace(string(stderr))
		if detail == "" {
			detail = strings.TrimSpace(string(stdout))
		}
		s.registry.logError("docker push", ref, fmt.Errorf("%w: %s", cause, detail))
		return "", errors.New("image push failed or returned no digest; inspect registry")
	}
	observed, err := s.registry.registryDigest(ref)
	if err != nil || observed != digest {
		if err == nil {
			s.registry.logError("registry verify digest", ref, fmt.Errorf("expected %s, observed %q", digest, observed))
		}
		return digest, errors.New("published digest could not be verified")
	}
	return digest, nil
}

func readPushDigest(r io.Reader) (string, error) {
	scanner := bufio.NewScanner(r)
	var digest string
	for scanner.Scan() {
		if match := pushedDigest.FindStringSubmatch(scanner.Text()); match != nil {
			digest = match[1]
		}
	}
	return digest, scanner.Err()
}

func buildImage(dir, commit, destination string, image imageSpec) error {
	// Only tracked source in the configured subtree enters the Docker build context.
	tree := commit
	if subdir := filepath.Clean(image.Context); subdir != "." {
		tree += ":" + subdir
	}
	workspace, err := os.MkdirTemp(dir, "build-")
	if err != nil {
		return errors.New("could not allocate image workspace")
	}
	defer os.RemoveAll(workspace)
	archive := filepath.Join(workspace, "context.tar")
	if _, err := git(dir, "archive", "--format=tar", "-o", archive, tree); err != nil {
		return errors.New("could not archive build context")
	}
	input, err := os.Open(archive)
	if err != nil {
		return errors.New("could not read build context")
	}
	defer input.Close()
	file, err := filepath.Rel(image.Context, image.Dockerfile)
	if err != nil {
		return errors.New("invalid Dockerfile path")
	}
	args := []string{"build", "--file", file, "--tag", destination}
	var keys []string
	for k := range image.BuildArgs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--build-arg", k+"="+image.BuildArgs[k])
	}
	args = append(args, "-")
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	build := command(ctx, dir, "docker", args...)
	// BuildKit sessions resolve registry credentials via the client's Docker config.
	// Give builds an empty home, including for repository-selected frontends.
	cleanHome, err := os.MkdirTemp(dir, "build-home-")
	if err != nil {
		return errors.New("could not isolate build")
	}
	build.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + cleanHome, "DOCKER_CONFIG=" + cleanHome}
	build.Stdin = input
	if err = build.Run(); err != nil {
		return errors.New("Docker build failed")
	}

	return nil
}
