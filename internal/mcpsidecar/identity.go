// Package mcpsidecar consumes the MCP authorization sidecar's upstream identity.
package mcpsidecar

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"regexp"
)

const (
	tokenHeader     = "Mcp-Auth-Upstream-Token"
	principalHeader = "Mcp-Auth-Principal"
	grantHeader     = "Mcp-Auth-Grant-Id"
)

var (
	credential = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
	grant      = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

type Config struct {
	token     [32]byte
	principal string
}

// FromEnv requires an explicit owner principal, in the sidecar's PathEscape
// wire format. Only that OAuth principal receives the application's owner ACL.
func FromEnv(env func(string) string) (Config, error) {
	secret, principal := env("MCP_SIDECAR_UPSTREAM_TOKEN"), env("MCP_SIDECAR_PRINCIPAL")
	if secret == "" && principal == "" {
		return Config{}, nil
	}
	decoded, err := url.PathUnescape(principal)
	if !validCredential(secret) || len(principal) == 0 || len(principal) > 2048 || err != nil || url.PathEscape(decoded) != principal || principal == "static" {
		return Config{}, errors.New("configure MCP_SIDECAR_UPSTREAM_TOKEN and the exact escaped MCP_SIDECAR_PRINCIPAL")
	}
	return Config{token: sha256.Sum256([]byte(secret)), principal: principal}, nil
}

func (c Config) Enabled() bool { return c.principal != "" }

func validCredential(value string) bool {
	return len(value) >= 32 && len(value) <= 512 && credential.MatchString(value)
}

func (c Config) CheckKey(key string) error {
	digest := sha256.Sum256([]byte(key))
	if c.Enabled() && subtle.ConstantTimeCompare(c.token[:], digest[:]) == 1 {
		return errors.New("MCP sidecar upstream token must differ from the business API key")
	}
	return nil
}

// Grant accepts only a trusted proxy request carrying one OAuth identity.
// Business keys are processed separately by the application's existing auth.
func (c Config) Grant(r *http.Request) string {
	if !c.Enabled() || len(r.Header.Values("Authorization")) != 0 {
		return ""
	}
	tokens, principals, grants := r.Header.Values(tokenHeader), r.Header.Values(principalHeader), r.Header.Values(grantHeader)
	if len(tokens) != 1 || len(principals) != 1 || principals[0] != c.principal || len(grants) != 1 || !grant.MatchString(grants[0]) || !validCredential(tokens[0]) {
		return ""
	}
	actual := sha256.Sum256([]byte(tokens[0]))
	if subtle.ConstantTimeCompare(actual[:], c.token[:]) != 1 {
		return ""
	}
	return grants[0]
}
