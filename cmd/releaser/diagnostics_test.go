package main

import (
	"bytes"
	"errors"
	"log"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
)

func TestRemoteErrorLogs(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)

	credential := registryCredentials{username: "operator", password: "private-fixture"}
	ref, err := name.NewTag("example.com/demo:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	credential.logError("docker push", ref, errors.New("denied: private-fixture "+basicCredential(credential.username, credential.password)))
	logRemoteError("git push", "https://user:pass@example.com/demo?token=hidden", &exec.ExitError{Stderr: []byte("remote: protected tag\nAuthorization: Bearer abcdefgh")})
	for _, want := range []string{"docker push", "example.com/demo:1.0.0", "denied", "git push", "remote: protected tag"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, secret := range []string{credential.password, basicCredential(credential.username, credential.password), "pass@", "hidden", "abcdefgh"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("credential appeared in diagnostics")
		}
	}
}

func TestFailedGitPushWritesControllerLog(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	dir := t.TempDir()
	if _, err := git(dir, "init", "--bare"); err != nil {
		t.Fatal(err)
	}
	p := project{Repository: filepath.Join(dir, "missing.git")}
	_, err := p.remoteGit(dir, "push", "--porcelain", p.Repository, "refs/tags/v1:refs/tags/v1")
	if err == nil || !strings.Contains(logs.String(), "git push") || !strings.Contains(logs.String(), "src refspec") {
		t.Fatalf("missing Git rejection: %s", logs.String())
	}
}
