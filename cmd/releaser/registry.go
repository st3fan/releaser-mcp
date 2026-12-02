package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

type registryCredentials struct {
	host     string
	username string
	password string
}

func registryFromEnv() (registryCredentials, error) {
	raw, user, password := os.Getenv("REGISTRY_URL"), os.Getenv("REGISTRY_USERNAME"), os.Getenv("REGISTRY_PASSWORD")
	if raw == "" && user == "" && password == "" {
		return registryCredentials{}, nil
	}
	if raw == "" || user == "" || password == "" {
		return registryCredentials{}, errors.New("set REGISTRY_URL, REGISTRY_USERNAME and REGISTRY_PASSWORD together")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return registryCredentials{}, errors.New("REGISTRY_URL must be a registry hostname or HTTPS origin without a repository path")
	}
	reg, err := name.NewRegistry(strings.ToLower(u.Host))
	if err != nil {
		return registryCredentials{}, errors.New("invalid REGISTRY_URL host")
	}
	return registryCredentials{reg.RegistryStr(), user, password}, nil
}

// Resolve keeps credentials scoped to one registry and preserves existing Docker
// configuration for projects published elsewhere.
func (c registryCredentials) Resolve(target authn.Resource) (authn.Authenticator, error) {
	if target.RegistryStr() == c.host {
		return &authn.Basic{Username: c.username, Password: c.password}, nil
	}
	return authn.DefaultKeychain.Resolve(target)
}

func (c registryCredentials) pushConfig(dir string, ref name.Tag) ([]string, error) {
	if ref.RegistryStr() != c.host {
		return nil, nil
	}
	key := c.host
	if key == name.DefaultRegistry {
		key = authn.DefaultAuthKey
	}
	auth := basicCredential(c.username, c.password)
	data, err := json.Marshal(map[string]any{"auths": map[string]any{key: map[string]string{"auth": auth}}})
	if err != nil {
		return nil, err
	}
	privateDir, err := os.MkdirTemp(dir, "push-config-")
	if err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(privateDir, "config.json"), data, 0600); err != nil {
		return nil, err
	}
	return []string{"--config", privateDir}, nil
}

func (c registryCredentials) logError(operation string, ref name.Tag, err error) {
	logRemoteError(operation, ref.Name(), err, c.password, basicCredential(c.username, c.password))
}
