package repository

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/url"
	"strings"
)

const (
	// SideloadRepositoryKey is the stable namespace for extensions installed from local files.
	SideloadRepositoryKey = "local:sideload:v1"
	repositoryIdentityV1  = "moku-repository-identity:v1\n"
)

// RepositoryIdentityKey returns a deterministic, non-reversible identity for a repository URL.
// It deliberately preserves the path and raw query because either may select a different index.
// Userinfo and fragments are excluded: credentials and browser-only fragments are not repository identity.
func RepositoryIdentityKey(indexURL string) (string, error) {
	raw := strings.TrimSpace(indexURL)
	if raw == "" {
		return "", errors.New("repository index URL is empty")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("repository index URL is invalid")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("repository index URL must use http or https")
	}
	if u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return "", errors.New("repository index URL must be absolute and include a host")
	}

	hostname := strings.ToLower(u.Hostname())
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		u.Host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		u.Host = "[" + hostname + "]"
	} else {
		u.Host = hostname
	}

	u.User = nil
	u.Fragment = ""
	u.RawFragment = ""

	sum := sha256.Sum256([]byte(repositoryIdentityV1 + u.String()))
	return "repo:v1:" + hex.EncodeToString(sum[:]), nil
}
