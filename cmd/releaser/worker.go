package main

import (
	"bufio"
	"context"
	"errors"
	"io"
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
	if _, err = git(dir, "init", "--bare", "--quiet"); err != nil {
		return errors.New("could not initialize workspace")
	}
	if _, err = git(dir, "fetch", "--quiet", "--no-tags", "--depth=1", p.Repository, job.Commit); err != nil {
		return errors.New("could not fetch commit")
	}
	fetched, err := git(dir, "rev-parse", "FETCH_HEAD^{commit}")
	if err != nil || fetched != job.Commit {
		return errors.New("fetched commit mismatch")
	}
	tagRef := "refs/tags/" + job.Tag
	out, err := git(dir, "ls-remote", "--refs", p.Repository, tagRef)
	if err != nil || out != "" {
		return errors.New("Git tag exists or could not be checked")
	}
	ref, err := name.NewTag(job.Image)
	if err != nil {
		return errors.New("invalid image reference")
	}
	digest, err := s.registry.registryDigest(ref)
	if err != nil {
		return err
	}
	if digest != "" {
		return errors.New("destination image tag already exists")
	}
	if _, err = git(dir, "tag", job.Tag, job.Commit); err != nil {
		return errors.New("could not create local tag")
	}

	if err := buildImage(dir, job.Commit, job.Image, p.Images[0]); err != nil {
		return err
	}

	job.Status = "publishing"
	if err = s.save(*job); err != nil {
		return errors.New("could not persist build outcome")
	}
	digest, err = s.registry.registryDigest(ref)
	if err != nil {
		return err
	}
	if digest != "" {
		return errors.New("destination image tag already exists")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	args, err := s.registry.pushConfig(dir, ref)
	if err != nil {
		return errors.New("could not configure registry authentication")
	}
	push := command(ctx, dir, "docker", append(args, "push", job.Image)...)
	// Keep only the digest line. Progress and CLI diagnostics can contain local details.
	output, err := push.StdoutPipe()
	if err != nil {
		return errors.New("could not read publication output")
	}
	if err = push.Start(); err != nil {
		return errors.New("could not start image push")
	}
	digest, readErr := readPushDigest(output)
	if err = push.Wait(); err != nil || readErr != nil || digest == "" {
		return errors.New("image push failed or returned no digest; inspect registry")
	}
	job.Digest = digest
	if err = s.save(*job); err != nil {
		return errors.New("could not persist image digest")
	}
	observed, err := s.registry.registryDigest(ref)
	if err != nil || observed != digest {
		return errors.New("published digest could not be verified")
	}
	if _, err = git(dir, "push", "--porcelain", p.Repository, tagRef+":"+tagRef); err != nil {
		return errors.New("image published but Git tag push failed")
	}
	out, err = git(dir, "ls-remote", "--refs", p.Repository, tagRef)
	fields := strings.Fields(out)
	if err != nil || len(fields) != 2 || fields[0] != job.Commit {
		return errors.New("remote Git tag could not be verified")
	}
	return nil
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
	archive := filepath.Join(dir, "context.tar")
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
