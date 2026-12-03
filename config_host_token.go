// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"fmt"
	"strings"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
)

const hostTokenOperation = "resolve_host_token" // #nosec G101 -- fixed telemetry operation identifier, not a credential

// hostGitHubAppToken holds the parsed host-injected GitHub App installation
// token envelope ({token, scope_id}) from top-level request config. Its fields
// are never logged or echoed into errors.
type hostGitHubAppToken struct {
	Token   string
	ScopeID string
	Present bool
	Invalid bool
}

// parseHostGitHubAppToken extracts the top-level host_github_app_token object
// without inspecting or echoing values into errors. Unknown keys inside the
// object are tolerated so the host can add metadata fields without breaking
// older collector binaries.
func parseHostGitHubAppToken(raw map[string]any) hostGitHubAppToken {
	if raw == nil {
		return hostGitHubAppToken{}
	}
	value, exists := raw[hostMintedTokenKey]
	if !exists {
		return hostGitHubAppToken{}
	}
	obj, ok := value.(map[string]any)
	if !ok || obj == nil {
		return hostGitHubAppToken{Present: true, Invalid: true}
	}
	var parsed hostGitHubAppToken
	parsed.Present = true
	if rawToken, ok := obj["token"]; ok {
		token, isStr := rawToken.(string)
		if !isStr {
			parsed.Invalid = true
			return parsed
		}
		parsed.Token = strings.TrimSpace(token)
	}
	if rawScope, ok := obj["scope_id"]; ok {
		scopeID, isStr := rawScope.(string)
		if !isStr {
			parsed.Invalid = true
			return parsed
		}
		parsed.ScopeID = strings.TrimSpace(scopeID)
	}
	return parsed
}

// resolveHostMintedToken enforces the fail-closed host_minted contract: the
// host_github_app_token object must be present, valid, carry a non-empty token,
// and bind to the matched target's canonical scope_id. Any fault fails
// terminal as registry_auth_denied without leaking token material.
func resolveHostMintedToken(hostToken hostGitHubAppToken, scopeID string) (string, error) {
	if !hostToken.Present || hostToken.Invalid || hostToken.Token == "" || hostToken.ScopeID == "" || hostToken.ScopeID != scopeID {
		return "", hostTokenAuthDenied()
	}
	return hostToken.Token, nil
}

func hostTokenAuthDenied() error {
	return regfail.RegistryFailure{
		Class:   regfail.RegistryFailureAuthDenied,
		Message: "registry collector failed: " + regfail.RegistryFailureAuthDenied,
		Details: "provider=ghcr operation=" + hostTokenOperation,
		Cause: httpx.HTTPError{
			Provider:  "ghcr",
			Message:   "host-minted token unavailable or scope mismatch",
			Operation: hostTokenOperation,
		},
	}
}

// validateTargetAuth validates static auth configuration for one target and
// normalizes runtime auth_mode values to the factschema AuthMode enum.
func validateTargetAuth(provider oci.Provider, discover bool, target targetJSON) (oci.AuthMode, bool, error) {
	rawAuthMode := strings.TrimSpace(target.AuthMode)
	hasBearerEnv := strings.TrimSpace(target.BearerTokenEnv) != ""
	hasUserEnv := strings.TrimSpace(target.UsernameEnv) != ""
	hasPassEnv := strings.TrimSpace(target.PasswordEnv) != ""

	if rawAuthMode == runtime.AuthModeHostMinted {
		if provider != oci.ProviderGHCR {
			return "", false, fmt.Errorf("auth_mode %q is only supported for ghcr targets", runtime.AuthModeHostMinted)
		}
		if hasBearerEnv || hasUserEnv || hasPassEnv {
			return "", false, fmt.Errorf("auth_mode %q cannot be combined with username_env, password_env, or bearer_token_env", runtime.AuthModeHostMinted)
		}
		return oci.AuthModeCredentialed, true, nil
	}

	authMode := oci.AuthMode(rawAuthMode)
	if provider != oci.ProviderGHCR {
		return authMode, false, nil
	}
	switch authMode {
	case "", oci.AuthModeUnknown, oci.AuthModeAnonymous, oci.AuthModeCredentialed:
	default:
		return "", false, fmt.Errorf("unsupported ghcr auth_mode")
	}
	if hasBearerEnv && (hasUserEnv || hasPassEnv) {
		return "", false, fmt.Errorf("ghcr target cannot combine bearer_token_env with username_env or password_env")
	}
	if discover {
		if authMode == oci.AuthModeAnonymous || authMode == oci.AuthModeUnknown {
			return "", false, fmt.Errorf("ghcr org discovery does not support %s auth_mode", authMode)
		}
		if !hasBearerEnv && !hasPassEnv {
			return "", false, fmt.Errorf("ghcr org discovery requires auth_mode %q, bearer_token_env, or password_env", runtime.AuthModeHostMinted)
		}
		if authMode == "" {
			authMode = oci.AuthModeCredentialed
		}
	} else if hasBearerEnv && authMode == "" {
		authMode = oci.AuthModeCredentialed
	}
	return authMode, false, nil
}

// applyMatchedTargetAuth binds per-claim runtime credentials to the target
// that matched the claim scope. Checking runtime env/token presence only on
// the matched target avoids failing a multi-target activation over an
// unrelated sibling target's credentials.
func applyMatchedTargetAuth(
	mapped runtime.TargetConfig,
	target targetJSON,
	scope string,
	hostToken hostGitHubAppToken,
	hostMinted bool,
) (runtime.TargetConfig, error) {
	if hostMinted {
		token, err := resolveHostMintedToken(hostToken, scope)
		if err != nil {
			return runtime.TargetConfig{}, err
		}
		mapped.BearerToken = token
		mapped.AuthMode = oci.AuthModeCredentialed
		return mapped, nil
	}
	if mapped.Provider == oci.ProviderGHCR {
		if strings.TrimSpace(target.BearerTokenEnv) != "" && strings.TrimSpace(mapped.BearerToken) == "" {
			return runtime.TargetConfig{}, fmt.Errorf("ghcr bearer_token_env is not set or empty")
		}
		if mapped.IsDiscoveryTarget() && strings.TrimSpace(target.PasswordEnv) != "" && strings.TrimSpace(mapped.Password) == "" {
			return runtime.TargetConfig{}, fmt.Errorf("ghcr password_env is not set or empty")
		}
	}
	return mapped, nil
}
