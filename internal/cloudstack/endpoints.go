package cloudstack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/geekychris/chief/internal/config"
)

// KeychainService is the macOS Keychain generic-password service chief
// reads endpoint tokens from; the account is the endpoint name:
//
//	security add-generic-password -s chief-cloudstack -a <name> -w <token>
const KeychainService = "chief-cloudstack"

// TokenEnvVar is the env var consulted first for an endpoint's token:
// CHIEF_CLOUDSTACK_TOKEN_<NAME> with NAME upper-cased and every
// non-alphanumeric rune replaced by '_' ("home-lab" → HOME_LAB).
func TokenEnvVar(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return "CHIEF_CLOUDSTACK_TOKEN_" + b.String()
}

// keychainLookup is swapped in tests.
var keychainLookup = func(ctx context.Context, service, account string) (string, error) {
	if _, err := exec.LookPath("security"); err != nil {
		return "", err
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "security", "find-generic-password", "-s", service, "-a", account, "-w").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// ResolveToken finds the bearer token for an endpoint: env var →
// Keychain → plaintext config fallback. Empty token is an error — every
// cloud_stack route requires auth.
func ResolveToken(ctx context.Context, ep config.CloudStackEndpoint) (string, error) {
	if v := strings.TrimSpace(os.Getenv(TokenEnvVar(ep.Name))); v != "" {
		return v, nil
	}
	if v, err := keychainLookup(ctx, KeychainService, ep.Name); err == nil && v != "" {
		return v, nil
	}
	if ep.Token != "" {
		return ep.Token, nil
	}
	return "", fmt.Errorf("no token for cloud_stack endpoint %q: set %s or run `security add-generic-password -s %s -a %s -w <token>`",
		ep.Name, TokenEnvVar(ep.Name), KeychainService, ep.Name)
}

// ClientFor builds a client for the named endpoint (empty = default).
func ClientFor(ctx context.Context, cfg config.CloudStackConfig, name string) (*Client, error) {
	ep, err := cfg.Endpoint(name)
	if err != nil {
		return nil, err
	}
	if ep.URL == "" {
		return nil, errors.New("cloud_stack endpoint " + ep.Name + " has no url")
	}
	tok, err := ResolveToken(ctx, ep)
	if err != nil {
		return nil, err
	}
	return New(ep.Name, ep.URL, tok), nil
}
