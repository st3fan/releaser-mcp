package main

import (
	"testing"

	dockerconfig "github.com/docker/cli/cli/config"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

func TestDockerHubCredentials(t *testing.T) {
	t.Setenv("REGISTRY_URL", "https://docker.io")
	t.Setenv("REGISTRY_USERNAME", "example")
	t.Setenv("REGISTRY_PASSWORD", "test-token")
	credentials, err := registryFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.NewTag("docker.io/example/demo:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := credentials.Resolve(ref)
	if err != nil {
		t.Fatal(err)
	}
	basic, err := auth.Authorization()
	if err != nil || basic.Username != "example" || basic.Password != "test-token" {
		t.Fatal("digest lookup did not resolve Docker Hub credentials")
	}
	args, err := credentials.pushConfig(t.TempDir(), ref)
	if err != nil || len(args) != 2 {
		t.Fatal("expected a scoped Docker CLI config")
	}
	cfg, err := dockerconfig.Load(args[1])
	if err != nil {
		t.Fatal(err)
	}
	hub, err := cfg.GetAuthConfig(authn.DefaultAuthKey)
	if err != nil || hub.Username != "example" || hub.Password != "test-token" {
		t.Fatal("Docker CLI could not resolve Hub credentials")
	}
	other, err := name.NewTag("registry.example.org/example/demo:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	args, err = credentials.pushConfig(t.TempDir(), other)
	if err != nil || len(args) != 0 {
		t.Fatal("unrelated registry received a push config")
	}
}
