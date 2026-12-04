package docker

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRegistryDomain(t *testing.T) {
	tests := []struct {
		image string
		want  string
	}{
		{"nginx", "docker.io"},
		{"nginx:latest", "docker.io"},
		{"library/nginx", "docker.io"},
		{"fanuelsen/repull:v1.2.3", "docker.io"},
		{"ghcr.io/fanuelsen/repull:latest", "ghcr.io"},
		{"registry.example.com:5000/team/app", "registry.example.com:5000"},
		{"localhost:5000/app", "localhost:5000"},
		{"index.docker.io/library/nginx", "docker.io"},
		{"Example.com/app", "Example.com"},
	}

	for _, tt := range tests {
		t.Run(tt.image, func(t *testing.T) {
			got := registryDomain(tt.image)
			if got != tt.want {
				t.Errorf("registryDomain(%q) = %q, want %q", tt.image, got, tt.want)
			}
		})
	}
}

// writeDockerConfig writes a config.json into a temp dir and points
// DOCKER_CONFIG at it for the duration of the test.
func writeDockerConfig(t *testing.T, content string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dir)
}

// decodeForTest decodes the RegistryAuth string back into an authConfig.
func decodeForTest(t *testing.T, encoded string) authConfig {
	t.Helper()
	raw, err := base64.URLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("failed to decode auth: %v", err)
	}
	var auth authConfig
	if err := json.Unmarshal(raw, &auth); err != nil {
		t.Fatalf("failed to unmarshal auth: %v", err)
	}
	return auth
}

func TestRegistryAuthFor(t *testing.T) {
	// Never read the real ~/.docker/config.json (CI runners have one), and
	// never print a password or encoded auth in a failure message: a
	// public CI log would show it.
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	t.Run("inline auth entry", func(t *testing.T) {
		writeDockerConfig(t, `{"auths": {"ghcr.io": {"auth": "`+b64("user:secret")+`"}}}`)

		encoded := RegistryAuthFor("ghcr.io/fanuelsen/private:latest")
		if encoded == "" {
			t.Fatal("expected credentials, got none")
		}
		auth := decodeForTest(t, encoded)
		if auth.Username != "user" || auth.Password != "secret" {
			t.Errorf("got username %q, want %q; password not printed", auth.Username, "user")
		}
	})

	t.Run("docker hub legacy key", func(t *testing.T) {
		writeDockerConfig(t, `{"auths": {"https://index.docker.io/v1/": {"auth": "`+b64("hubuser:hubpass")+`"}}}`)

		encoded := RegistryAuthFor("fanuelsen/private:latest")
		if encoded == "" {
			t.Fatal("expected credentials, got none")
		}
		auth := decodeForTest(t, encoded)
		if auth.Username != "hubuser" || auth.Password != "hubpass" {
			t.Errorf("got username %q, want %q; password not printed", auth.Username, "hubuser")
		}
	})

	t.Run("scheme-prefixed registry key", func(t *testing.T) {
		writeDockerConfig(t, `{"auths": {"https://registry.example.com": {"auth": "`+b64("a:b")+`"}}}`)

		if RegistryAuthFor("registry.example.com/app") == "" {
			t.Error("expected credentials for scheme-prefixed key, got none")
		}
	})

	t.Run("username and password fields", func(t *testing.T) {
		writeDockerConfig(t, `{"auths": {"ghcr.io": {"username": "u", "password": "p"}}}`)

		auth := decodeForTest(t, RegistryAuthFor("ghcr.io/x/y"))
		if auth.Username != "u" || auth.Password != "p" {
			t.Errorf("got username %q, want %q; password not printed", auth.Username, "u")
		}
	})

	t.Run("password containing colons", func(t *testing.T) {
		writeDockerConfig(t, `{"auths": {"ghcr.io": {"auth": "`+b64("user:pa:ss:word")+`"}}}`)

		auth := decodeForTest(t, RegistryAuthFor("ghcr.io/x/y"))
		if auth.Username != "user" || auth.Password != "pa:ss:word" {
			t.Errorf("got username %q, want %q; password not printed", auth.Username, "user")
		}
	})

	t.Run("unpadded base64", func(t *testing.T) {
		writeDockerConfig(t, `{"auths": {"ghcr.io": {"auth": "`+base64.RawStdEncoding.EncodeToString([]byte("u:p"))+`"}}}`)

		auth := decodeForTest(t, RegistryAuthFor("ghcr.io/x/y"))
		if auth.Username != "u" || auth.Password != "p" {
			t.Errorf("got username %q, want %q; password not printed", auth.Username, "u")
		}
	})

	t.Run("no entry for registry", func(t *testing.T) {
		writeDockerConfig(t, `{"auths": {"ghcr.io": {"auth": "`+b64("u:p")+`"}}}`)

		if got := RegistryAuthFor("registry.example.com/app"); got != "" {
			t.Errorf("expected no credentials for unrelated registry, got some (value not printed)")
		}
	})

	t.Run("missing config file", func(t *testing.T) {
		t.Setenv("DOCKER_CONFIG", t.TempDir())

		if got := RegistryAuthFor("nginx"); got != "" {
			t.Errorf("expected no credentials without config file, got some (value not printed)")
		}
	})

	t.Run("empty auth entry", func(t *testing.T) {
		// Credential-helper setups leave empty entries in auths.
		writeDockerConfig(t, `{"auths": {"ghcr.io": {}}, "credsStore": "desktop"}`)

		if got := RegistryAuthFor("ghcr.io/x/y"); got != "" {
			t.Errorf("expected no credentials from empty entry, got some (value not printed)")
		}
	})
}
