// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"errors"
	"strings"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
)

func TestResolveTargetGHCROrgDiscoveryHostMinted(t *testing.T) {
	t.Parallel()

	const (
		wantScope = "oci-registry://ghcr.io/example-org"
		wantToken = "ghs_synthetic_host_minted_token_1"
	)
	config := map[string]any{
		"targets": []any{
			map[string]any{
				"provider":         "ghcr",
				"org":              " Example-Org ",
				"scope_id":         wantScope,
				"auth_mode":        runtime.AuthModeHostMinted,
				"repository_limit": 250,
				"api_base_url":     "http://127.0.0.1:8080",
			},
		},
		"host_github_app_token": map[string]any{
			"token":      "  " + wantToken + "  ",
			"scope_id":   wantScope,
			"expires_at": "2030-01-01T00:00:00Z", // future optional host metadata ignored cleanly
		},
	}

	target, _, err := resolveTarget(config, wantScope, blankGetenv)
	if err != nil {
		t.Fatalf("resolveTarget() error = %v", err)
	}
	if !target.IsDiscoveryTarget() {
		t.Fatal("IsDiscoveryTarget() = false, want true")
	}
	if target.Org != "example-org" {
		t.Fatalf("Org = %q, want example-org", target.Org)
	}
	if target.Registry != "ghcr.io" {
		t.Fatalf("Registry = %q, want ghcr.io", target.Registry)
	}
	if target.SourceURI != "oci://ghcr.io/example-org" {
		t.Fatalf("SourceURI = %q, want oci://ghcr.io/example-org", target.SourceURI)
	}
	if target.AuthMode != oci.AuthModeCredentialed {
		t.Fatalf("AuthMode = %q, want %q (factschema enum)", target.AuthMode, oci.AuthModeCredentialed)
	}
	if target.BearerToken != wantToken {
		t.Fatalf("BearerToken = %q, want %q", target.BearerToken, wantToken)
	}
	if target.RepositoryLimit != 250 {
		t.Fatalf("RepositoryLimit = %d, want 250", target.RepositoryLimit)
	}
	if target.APIBaseURL != "http://127.0.0.1:8080" {
		t.Fatalf("APIBaseURL = %q, want http://127.0.0.1:8080", target.APIBaseURL)
	}
	if scope, err := target.ScopeID(); err != nil || scope != wantScope {
		t.Fatalf("ScopeID() = (%q, %v), want %q", scope, err, wantScope)
	}
}

func TestResolveTargetGHCRBearerTokenEnvAndSingleRepoHostMinted(t *testing.T) {
	t.Parallel()

	t.Run("org discovery with bearer_token_env defaults auth_mode and source_uri", func(t *testing.T) {
		t.Parallel()
		const wantScope = "oci-registry://ghcr.io/example-org"
		env := func(key string) string {
			if key == "GHCR_DISCOVERY_TOKEN" {
				return "ghp_synthetic_env_token"
			}
			return ""
		}
		target, _, err := resolveTarget(map[string]any{
			"provider":         "ghcr",
			"org":              "example-org",
			"bearer_token_env": "GHCR_DISCOVERY_TOKEN",
		}, wantScope, env)
		if err != nil {
			t.Fatalf("resolveTarget() error = %v", err)
		}
		if target.BearerToken != "ghp_synthetic_env_token" {
			t.Fatalf("BearerToken = %q", target.BearerToken)
		}
		if target.AuthMode != oci.AuthModeCredentialed {
			t.Fatalf("AuthMode = %q, want credentialed", target.AuthMode)
		}
		if target.SourceURI != "oci://ghcr.io/example-org" {
			t.Fatalf("SourceURI = %q", target.SourceURI)
		}
	})

	t.Run("single repo ghcr with bearer_token_env resolves token", func(t *testing.T) {
		t.Parallel()
		const wantScope = "oci-registry://ghcr.io/example-org/service"
		env := func(key string) string {
			if key == "GHCR_REPO_TOKEN" {
				return "ghp_synthetic_repo_token"
			}
			return ""
		}
		target, _, err := resolveTarget(map[string]any{
			"provider":         "ghcr",
			"repository":       "example-org/service",
			"bearer_token_env": "GHCR_REPO_TOKEN",
			"source_uri":       "https://ghcr.io/v2/example-org/service",
		}, wantScope, env)
		if err != nil {
			t.Fatalf("resolveTarget() error = %v", err)
		}
		if target.IsDiscoveryTarget() {
			t.Fatal("single-repo target reported IsDiscoveryTarget() = true")
		}
		if target.BearerToken != "ghp_synthetic_repo_token" {
			t.Fatalf("BearerToken = %q", target.BearerToken)
		}
		if target.AuthMode != oci.AuthModeCredentialed {
			t.Fatalf("AuthMode = %q, want credentialed", target.AuthMode)
		}
	})

	t.Run("single repo ghcr with host_minted validates host token", func(t *testing.T) {
		t.Parallel()
		const wantScope = "oci-registry://ghcr.io/example-org/service"
		target, _, err := resolveTarget(map[string]any{
			"provider":   "ghcr",
			"repository": "example-org/service",
			"auth_mode":  runtime.AuthModeHostMinted,
			"source_uri": "https://ghcr.io/v2/example-org/service",
			"host_github_app_token": map[string]any{
				"token":    "ghs_single_repo_host_token",
				"scope_id": wantScope,
			},
		}, wantScope, blankGetenv)
		if err != nil {
			t.Fatalf("resolveTarget() error = %v", err)
		}
		if target.BearerToken != "ghs_single_repo_host_token" {
			t.Fatalf("BearerToken = %q", target.BearerToken)
		}
		if target.AuthMode != oci.AuthModeCredentialed {
			t.Fatalf("AuthMode = %q, want credentialed", target.AuthMode)
		}
	})

	t.Run("multi-target host_minted only checks host token against matched scope", func(t *testing.T) {
		t.Parallel()
		const scopeA = "oci-registry://ghcr.io/org-alpha"
		const scopeB = "oci-registry://ghcr.io/org-beta"
		config := map[string]any{
			"targets": []any{
				map[string]any{
					"provider":  "ghcr",
					"org":       "org-alpha",
					"auth_mode": runtime.AuthModeHostMinted,
				},
				map[string]any{
					"provider":  "ghcr",
					"org":       "org-beta",
					"auth_mode": runtime.AuthModeHostMinted,
				},
			},
			"host_github_app_token": map[string]any{
				"token":    "ghs_token_for_beta",
				"scope_id": scopeB,
			},
		}
		target, _, err := resolveTarget(config, scopeB, blankGetenv)
		if err != nil {
			t.Fatalf("resolveTarget(scopeB) error = %v", err)
		}
		if target.Org != "org-beta" || target.BearerToken != "ghs_token_for_beta" {
			t.Fatalf("resolved target = org:%q token:%q", target.Org, target.BearerToken)
		}
		// Claiming scopeA with beta's token must fail closed as auth_denied.
		_, _, err = resolveTarget(config, scopeA, blankGetenv)
		var regErr regfail.RegistryFailure
		if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureAuthDenied {
			t.Fatalf("resolveTarget(scopeA with beta token) err = %v, want auth_denied", err)
		}
	})
}

func TestResolveTargetRejectsInvalidGHCRConfigs(t *testing.T) {
	t.Parallel()

	const scope = "oci-registry://ghcr.io/example-org"
	cases := []struct {
		name    string
		config  map[string]any
		scopeID string
		getenv  func(string) string
		wantErr string
		noEcho  string
	}{
		{
			name: "org and repository both set rejected",
			config: map[string]any{
				"provider":         "ghcr",
				"org":              "example-org",
				"repository":       "example-org/app",
				"bearer_token_env": "GHCR_TOKEN",
				"source_uri":       "oci://ghcr.io/example-org",
			},
			scopeID: scope,
			wantErr: "cannot configure both org and repository",
		},
		{
			name: "org rejected on non-ghcr provider",
			config: map[string]any{
				"provider":   "dockerhub",
				"org":        "example-org",
				"source_uri": "https://registry-1.docker.io",
			},
			scopeID: scope,
			wantErr: "org is only supported for ghcr targets",
		},
		{
			name: "api_base_url rejected on non-ghcr provider",
			config: map[string]any{
				"provider":     "dockerhub",
				"repository":   "library/busybox",
				"api_base_url": "https://api.github.com",
				"source_uri":   "https://registry-1.docker.io/v2/library/busybox",
			},
			scopeID: "oci-registry://docker.io/library/busybox",
			wantErr: "api_base_url is only supported for ghcr targets",
		},
		{
			name: "host_minted rejected on non-ghcr provider",
			config: map[string]any{
				"provider":   "dockerhub",
				"repository": "library/busybox",
				"auth_mode":  runtime.AuthModeHostMinted,
				"source_uri": "https://registry-1.docker.io/v2/library/busybox",
			},
			scopeID: "oci-registry://docker.io/library/busybox",
			wantErr: `auth_mode "host_minted" is only supported for ghcr targets`,
		},
		{
			name: "host_minted rejects static bearer_token_env",
			config: map[string]any{
				"provider":         "ghcr",
				"org":              "example-org",
				"auth_mode":        runtime.AuthModeHostMinted,
				"bearer_token_env": "GHCR_TOKEN",
			},
			scopeID: scope,
			wantErr: "cannot be combined with username_env, password_env, or bearer_token_env",
		},
		{
			name: "host_minted rejects static username_env",
			config: map[string]any{
				"provider":     "ghcr",
				"org":          "example-org",
				"auth_mode":    runtime.AuthModeHostMinted,
				"username_env": "GHCR_USER",
			},
			scopeID: scope,
			wantErr: "cannot be combined with username_env, password_env, or bearer_token_env",
		},
		{
			name: "host_minted rejects static password_env",
			config: map[string]any{
				"provider":     "ghcr",
				"org":          "example-org",
				"auth_mode":    runtime.AuthModeHostMinted,
				"password_env": "GHCR_PASS",
			},
			scopeID: scope,
			wantErr: "cannot be combined with username_env, password_env, or bearer_token_env",
		},
		{
			name: "ghcr rejects bearer_token_env combined with password_env",
			config: map[string]any{
				"provider":         "ghcr",
				"org":              "example-org",
				"bearer_token_env": "GHCR_TOKEN",
				"password_env":     "GHCR_PASS",
			},
			scopeID: scope,
			wantErr: "cannot combine bearer_token_env with username_env or password_env",
		},
		{
			name: "ghcr org discovery rejects anonymous auth_mode",
			config: map[string]any{
				"provider":         "ghcr",
				"org":              "example-org",
				"auth_mode":        "anonymous",
				"bearer_token_env": "GHCR_TOKEN",
			},
			scopeID: scope,
			wantErr: "does not support anonymous auth_mode",
		},
		{
			name: "ghcr org discovery rejects unknown auth_mode",
			config: map[string]any{
				"provider":         "ghcr",
				"org":              "example-org",
				"auth_mode":        "unknown",
				"bearer_token_env": "GHCR_TOKEN",
			},
			scopeID: scope,
			wantErr: "does not support unknown auth_mode",
		},
		{
			name: "ghcr org discovery requires credentials",
			config: map[string]any{
				"provider": "ghcr",
				"org":      "example-org",
			},
			scopeID: scope,
			wantErr: "ghcr org discovery requires auth_mode",
		},
		{
			name: "ghcr rejects unsupported auth_mode without echoing value",
			config: map[string]any{
				"provider":   "ghcr",
				"repository": "example-org/app",
				"auth_mode":  "secret-mode-value",
				"source_uri": "https://ghcr.io/v2/example-org/app",
			},
			scopeID: "oci-registry://ghcr.io/example-org/app",
			wantErr: "unsupported ghcr auth_mode",
			noEcho:  "secret-mode-value",
		},
		{
			name: "ghcr bearer_token_env unset fails closed",
			config: map[string]any{
				"provider":         "ghcr",
				"org":              "example-org",
				"bearer_token_env": "GHCR_MISSING_TOKEN",
			},
			scopeID: scope,
			wantErr: "ghcr bearer_token_env is not set or empty",
		},
		{
			name: "ghcr org password_env unset fails closed",
			config: map[string]any{
				"provider":     "ghcr",
				"org":          "example-org",
				"password_env": "GHCR_MISSING_PASS",
			},
			scopeID: scope,
			wantErr: "ghcr password_env is not set or empty",
		},
		{
			name: "ghcr org discovery rejects references",
			config: map[string]any{
				"provider":   "ghcr",
				"org":        "example-org",
				"auth_mode":  runtime.AuthModeHostMinted,
				"references": []string{"latest"},
			},
			scopeID: scope,
			wantErr: "references cannot be configured",
		},
		{
			name: "ghcr org discovery rejects non-loopback http api_base_url",
			config: map[string]any{
				"provider":     "ghcr",
				"org":          "example-org",
				"auth_mode":    runtime.AuthModeHostMinted,
				"api_base_url": "http://api.github.com",
			},
			scopeID: scope,
			wantErr: "must use https for non-loopback hosts",
		},
		{
			name: "ghcr org discovery rejects scope_id mismatch",
			config: map[string]any{
				"provider":  "ghcr",
				"org":       "example-org",
				"auth_mode": runtime.AuthModeHostMinted,
				"scope_id":  "oci-registry://ghcr.io/other-org",
			},
			scopeID: scope,
			wantErr: "does not match canonical target scope",
		},
		{
			name: "host_github_app_token inside target entry fails closed as unknown field",
			config: map[string]any{
				"targets": []any{
					map[string]any{
						"provider":  "ghcr",
						"org":       "example-org",
						"auth_mode": runtime.AuthModeHostMinted,
						"host_github_app_token": map[string]any{
							"token":    "ghs_leaked_in_target",
							"scope_id": scope,
						},
					},
				},
			},
			scopeID: scope,
			wantErr: "unknown field",
			noEcho:  "ghs_leaked_in_target",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			getenv := tc.getenv
			if getenv == nil {
				getenv = blankGetenv
			}
			_, _, err := resolveTarget(tc.config, tc.scopeID, getenv)
			if err == nil {
				t.Fatalf("resolveTarget() error = nil, want substring %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("resolveTarget() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
			if tc.noEcho != "" && strings.Contains(err.Error(), tc.noEcho) {
				t.Fatalf("resolveTarget() error = %q echoed %q", err.Error(), tc.noEcho)
			}
		})
	}
}

func TestResolveTargetHostMintedTokenFailuresNeverLeakSecret(t *testing.T) {
	t.Parallel()

	const (
		scope       = "oci-registry://ghcr.io/example-org"
		secretToken = "ghs_secret_canary_must_never_leak_42"
	)

	cases := []struct {
		name      string
		hostToken any
		include   bool
	}{
		{name: "missing host_github_app_token", include: false},
		{name: "nil host_github_app_token", include: true, hostToken: nil},
		{name: "bare string host_github_app_token", include: true, hostToken: secretToken},
		{name: "empty token", include: true, hostToken: map[string]any{"token": "   ", "scope_id": scope}},
		{name: "non-string token", include: true, hostToken: map[string]any{"token": 12345, "scope_id": scope}},
		{name: "non-string scope_id", include: true, hostToken: map[string]any{"token": secretToken, "scope_id": 12345}},
		{name: "missing scope_id", include: true, hostToken: map[string]any{"token": secretToken}},
		{name: "mismatched scope_id", include: true, hostToken: map[string]any{"token": secretToken, "scope_id": "oci-registry://ghcr.io/other-org"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := map[string]any{
				"targets": []any{
					map[string]any{
						"provider":  "ghcr",
						"org":       "example-org",
						"auth_mode": runtime.AuthModeHostMinted,
					},
				},
			}
			if tc.include {
				cfg["host_github_app_token"] = tc.hostToken
			}
			_, _, err := resolveTarget(cfg, scope, blankGetenv)
			if err == nil {
				t.Fatal("resolveTarget() error = nil, want RegistryFailureAuthDenied")
			}
			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureAuthDenied {
				t.Fatalf("error = %v, want RegistryFailureAuthDenied", err)
			}
			if strings.Contains(err.Error(), secretToken) {
				t.Fatalf("error leaked secret token: %q", err.Error())
			}
		})
	}
}
