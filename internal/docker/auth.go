package docker

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// dockerConfig models the subset of Docker's config.json we need.
type dockerConfig struct {
	Auths       map[string]dockerConfigAuth `json:"auths"`
	CredsStore  string                      `json:"credsStore"`
	CredHelpers map[string]string           `json:"credHelpers"`
}

type dockerConfigAuth struct {
	Auth          string `json:"auth"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	IdentityToken string `json:"identitytoken"`
}

// credHelperWarn makes sure the unsupported-credential-helper warning is
// logged once instead of on every pull of every cycle.
var credHelperWarn sync.Once

// plaintextWarn makes sure the unencrypted-transport warning is logged once.
var plaintextWarn sync.Once

// warnIfPlaintextTransport logs once when registry credentials are about to
// be sent over an unencrypted Docker connection. The credentials ride in the
// X-Registry-Auth header of every pull request; on a tcp:// host without TLS
// they cross the network in cleartext. The engine client only enables TLS
// for tcp:// when DOCKER_CERT_PATH is set; a unix:// socket never leaves the
// machine. No other DOCKER_HOST scheme is accepted.
func warnIfPlaintextTransport() {
	host := os.Getenv("DOCKER_HOST")
	if strings.HasPrefix(host, "tcp://") && os.Getenv("DOCKER_CERT_PATH") == "" {
		plaintextWarn.Do(func() {
			log.Printf("[WARN] Registry credentials will be sent unencrypted over %s — fine on an internal Docker network, but for a remote daemon use TLS (DOCKER_CERT_PATH)", host)
		})
	}
}

// RegistryAuthFor returns encoded credentials for the registry hosting
// imageName, the value of the X-Registry-Auth header on an image pull. Returns
// "" when no credentials are configured, which is fine for public images.
//
// The Docker daemon does not store registry credentials: `docker login`
// saves them client-side in config.json, and every API client must send
// them along with each pull request. Repull therefore reads the same file —
// $DOCKER_CONFIG/config.json, falling back to ~/.docker/config.json.
//
// Only inline base64 "auth" (or username/password) entries are supported.
// Credential helpers (credsStore/credHelpers) mean running an external
// program to obtain the secret and are deliberately not supported.
func RegistryAuthFor(imageName string) string {
	if imageName == "" {
		return ""
	}
	domain := registryDomain(imageName)

	cfg, err := loadDockerConfig()
	if err != nil {
		// A missing config file is normal when no registry needs auth.
		if !os.IsNotExist(err) {
			log.Printf("[WARN] Failed to read Docker config: %v", err)
		}
		return ""
	}

	entry, ok := lookupAuth(cfg, domain)
	if !ok {
		if cfg.CredsStore != "" || cfg.CredHelpers[domain] != "" {
			credHelperWarn.Do(func() {
				log.Printf("[WARN] Docker config uses a credential helper, which repull does not support; pulls will be unauthenticated unless config.json contains inline auths")
			})
		}
		return ""
	}

	auth := authConfig{
		ServerAddress: domain,
		Username:      entry.Username,
		Password:      entry.Password,
		IdentityToken: entry.IdentityToken,
	}

	// The "auth" field is base64(username:password) and takes precedence,
	// matching the Docker CLI's behavior.
	if entry.Auth != "" {
		if user, pass, ok := decodeAuthField(entry.Auth); ok {
			auth.Username = user
			auth.Password = pass
		}
	}

	if auth.Username == "" && auth.IdentityToken == "" {
		return ""
	}

	warnIfPlaintextTransport()
	return encodeAuth(auth)
}

// registryDomain returns the registry host of an image reference, following
// the distribution/reference rule. A name without '/' is on docker.io.
// Otherwise the first path segment is the registry if it is "localhost",
// contains '.' or ':', or is not all-lowercase; "index.docker.io" maps to
// docker.io; any other first segment is a Docker Hub namespace (docker.io).
// A tag or digest never affects the result.
func registryDomain(imageName string) string {
	first, _, found := strings.Cut(imageName, "/")
	if !found {
		return "docker.io"
	}
	switch {
	case first == "index.docker.io":
		return "docker.io"
	case first == "localhost",
		strings.ContainsAny(first, ".:"),
		strings.ToLower(first) != first:
		return first
	}
	return "docker.io"
}

// authConfig is the X-Registry-Auth payload the Docker Engine API expects.
type authConfig struct {
	Username      string `json:"username,omitempty"`
	Password      string `json:"password,omitempty"`
	IdentityToken string `json:"identitytoken,omitempty"`
	ServerAddress string `json:"serveraddress,omitempty"`
}

// encodeAuth returns the base64url-encoded JSON form of a, the format of the
// X-Registry-Auth header.
func encodeAuth(a authConfig) string {
	// Marshalling a struct of plain strings cannot fail.
	raw, _ := json.Marshal(a)
	return base64.URLEncoding.EncodeToString(raw)
}

// loadDockerConfig reads $DOCKER_CONFIG/config.json, falling back to
// ~/.docker/config.json — the same lookup order as the Docker CLI.
func loadDockerConfig() (*dockerConfig, error) {
	dir := os.Getenv("DOCKER_CONFIG")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		dir = filepath.Join(home, ".docker")
	}

	path := filepath.Join(dir, "config.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var cfg dockerConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	return &cfg, nil
}

// lookupAuth finds the auths entry for a registry domain. Docker Hub
// credentials are stored under a legacy key, and other registries may be
// keyed with or without a scheme prefix.
func lookupAuth(cfg *dockerConfig, domain string) (dockerConfigAuth, bool) {
	var keys []string
	if domain == "docker.io" {
		keys = []string{"https://index.docker.io/v1/", "index.docker.io", "docker.io"}
	} else {
		keys = []string{domain, "https://" + domain, "http://" + domain}
	}

	for _, key := range keys {
		if entry, ok := cfg.Auths[key]; ok {
			return entry, true
		}
	}
	return dockerConfigAuth{}, false
}

// decodeAuthField decodes a base64 "auth" entry into username and password.
// Tolerates missing padding, which older Docker versions wrote.
func decodeAuthField(auth string) (string, string, bool) {
	decoded, err := base64.StdEncoding.DecodeString(auth)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(auth)
		if err != nil {
			return "", "", false
		}
	}
	user, pass, ok := strings.Cut(string(decoded), ":")
	if !ok || user == "" {
		return "", "", false
	}
	return user, pass, true
}
