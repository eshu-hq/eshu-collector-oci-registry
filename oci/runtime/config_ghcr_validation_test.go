// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
)

func TestTargetConfigGHCRDiscoveryValidation(t *testing.T) {
	t.Parallel()

	t.Run("valid ghcr org discovery normalizes org and maps host_minted auth", func(t *testing.T) {
		t.Parallel()
		got, err := (TargetConfig{
			Provider:        oci.ProviderGHCR,
			Registry:        "ghcr.io",
			Org:             " Example-Org ",
			APIBaseURL:      "http://127.0.0.1:8080",
			ScopeIDOverride: "oci-registry://ghcr.io/example-org",
			AuthMode:        oci.AuthMode(AuthModeHostMinted),
			SourceURI:       "oci://ghcr.io/example-org",
		}).Validate()
		if err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
		if !got.IsDiscoveryTarget() || !got.DiscoverRepositories {
			t.Fatal("expected GHCR org target to be a discovery target")
		}
		if got.Org != "example-org" {
			t.Fatalf("Org = %q, want example-org", got.Org)
		}
		if got.AuthMode != oci.AuthModeCredentialed {
			t.Fatalf("AuthMode = %q, want %q", got.AuthMode, oci.AuthModeCredentialed)
		}
		if got.RepositoryLimit != defaultRepositoryLimit {
			t.Fatalf("RepositoryLimit = %d, want %d", got.RepositoryLimit, defaultRepositoryLimit)
		}
		scope, err := got.ScopeID()
		if err != nil || scope != "oci-registry://ghcr.io/example-org" {
			t.Fatalf("ScopeID() = (%q, %v)", scope, err)
		}
	})

	t.Run("valid ghcr org discovery accepts localhost http and https api_base_url", func(t *testing.T) {
		t.Parallel()
		for _, apiURL := range []string{"https://api.github.com", "http://localhost:9000", "http://[::1]:9000"} {
			got, err := (TargetConfig{
				Provider:        oci.ProviderGHCR,
				Registry:        "ghcr.io",
				Org:             "example-org",
				APIBaseURL:      apiURL,
				RepositoryLimit: 2000,
			}).Validate()
			if err != nil {
				t.Fatalf("Validate(api_base_url=%q) error = %v", apiURL, err)
			}
			if got.APIBaseURL != apiURL {
				t.Fatalf("APIBaseURL = %q, want %q", got.APIBaseURL, apiURL)
			}
		}
	})

	cases := []struct {
		name    string
		target  TargetConfig
		wantErr string
	}{
		{
			name: "org rejected on non-ghcr provider",
			target: TargetConfig{
				Provider:   oci.ProviderDockerHub,
				Registry:   "registry-1.docker.io",
				Repository: "library/busybox",
				Org:        "example-org",
			},
			wantErr: "org is only supported for ghcr targets",
		},
		{
			name: "api_base_url rejected on non-ghcr provider",
			target: TargetConfig{
				Provider:   oci.ProviderDockerHub,
				Registry:   "registry-1.docker.io",
				Repository: "library/busybox",
				APIBaseURL: "https://api.github.com",
			},
			wantErr: "api_base_url is only supported for ghcr targets",
		},
		{
			name: "org and repository both set rejected",
			target: TargetConfig{
				Provider:   oci.ProviderGHCR,
				Registry:   "ghcr.io",
				Org:        "example-org",
				Repository: "example-org/app",
			},
			wantErr: "org and repository cannot both be configured",
		},
		{
			name: "ghcr discovery requires org when DiscoverRepositories forced",
			target: TargetConfig{
				Provider:             oci.ProviderGHCR,
				Registry:             "ghcr.io",
				DiscoverRepositories: true,
			},
			wantErr: "org is required for ghcr repository discovery",
		},
		{
			name: "ghcr discovery rejects repository when forced",
			target: TargetConfig{
				Provider:             oci.ProviderGHCR,
				Registry:             "ghcr.io",
				Repository:           "example-org/app",
				DiscoverRepositories: true,
			},
			wantErr: "repository must be blank",
		},
		{
			name: "ghcr org rejects slash",
			target: TargetConfig{
				Provider: oci.ProviderGHCR,
				Registry: "ghcr.io",
				Org:      "example/org",
			},
			wantErr: "ghcr org must not contain slashes",
		},
		{
			name: "ghcr org rejects whitespace",
			target: TargetConfig{
				Provider: oci.ProviderGHCR,
				Registry: "ghcr.io",
				Org:      "example org",
			},
			wantErr: "ghcr org must not contain whitespace",
		},
		{
			name: "ghcr org rejects traversal segment",
			target: TargetConfig{
				Provider: oci.ProviderGHCR,
				Registry: "ghcr.io",
				Org:      "..",
			},
			wantErr: "ghcr org must be a valid path segment",
		},
		{
			name: "ghcr org rejects invalid character",
			target: TargetConfig{
				Provider: oci.ProviderGHCR,
				Registry: "ghcr.io",
				Org:      "bad@org",
			},
			wantErr: "ghcr org must be a valid path segment",
		},
		{
			name: "ghcr discovery rejects non-ghcr registry host",
			target: TargetConfig{
				Provider: oci.ProviderGHCR,
				Registry: "registry.example.com",
				Org:      "example-org",
			},
			wantErr: "ghcr repository discovery requires registry host ghcr.io",
		},
		{
			name: "ghcr discovery rejects references",
			target: TargetConfig{
				Provider:   oci.ProviderGHCR,
				Registry:   "ghcr.io",
				Org:        "example-org",
				References: []string{"latest"},
			},
			wantErr: "references cannot be configured",
		},
		{
			name: "ghcr discovery rejects anonymous auth_mode",
			target: TargetConfig{
				Provider: oci.ProviderGHCR,
				Registry: "ghcr.io",
				Org:      "example-org",
				AuthMode: oci.AuthModeAnonymous,
			},
			wantErr: "does not support anonymous auth_mode",
		},
		{
			name: "ghcr discovery rejects unknown auth_mode",
			target: TargetConfig{
				Provider: oci.ProviderGHCR,
				Registry: "ghcr.io",
				Org:      "example-org",
				AuthMode: oci.AuthModeUnknown,
			},
			wantErr: "does not support unknown auth_mode",
		},
		{
			name: "host_minted rejected on non-ghcr provider",
			target: TargetConfig{
				Provider:   oci.ProviderDockerHub,
				Registry:   "registry-1.docker.io",
				Repository: "library/busybox",
				AuthMode:   oci.AuthMode(AuthModeHostMinted),
			},
			wantErr: `auth_mode "host_minted" is only supported for ghcr targets`,
		},
		{
			name: "ghcr api_base_url rejects http on non-loopback host",
			target: TargetConfig{
				Provider:   oci.ProviderGHCR,
				Registry:   "ghcr.io",
				Org:        "example-org",
				APIBaseURL: "http://api.github.com",
			},
			wantErr: "must use https for non-loopback hosts",
		},
		{
			name: "ghcr api_base_url rejects query string",
			target: TargetConfig{
				Provider:   oci.ProviderGHCR,
				Registry:   "ghcr.io",
				Org:        "example-org",
				APIBaseURL: "https://api.github.com?foo=bar",
			},
			wantErr: "must not include query or fragment",
		},
		{
			name: "ghcr api_base_url rejects userinfo",
			target: TargetConfig{
				Provider:   oci.ProviderGHCR,
				Registry:   "ghcr.io",
				Org:        "example-org",
				APIBaseURL: "https://user:pass@api.github.com",
			},
			wantErr: "must not include credentials",
		},
		{
			name: "ghcr scope_id override mismatch fails closed",
			target: TargetConfig{
				Provider:        oci.ProviderGHCR,
				Registry:        "ghcr.io",
				Org:             "example-org",
				ScopeIDOverride: "oci-registry://ghcr.io/other-org",
			},
			wantErr: "does not match canonical target scope",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := tc.target.Validate()
			if err == nil {
				t.Fatalf("Validate() error = nil, want substring %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}

	if _, err := (TargetConfig{Provider: oci.ProviderGHCR, Registry: "ghcr.io", DiscoverRepositories: true}).ScopeID(); err == nil {
		t.Fatal("ScopeID() on blank-org GHCR discovery target = nil, want error")
	}
}

func TestSourceGHCRDiscoveryGenerationDistinguishesOrgs(t *testing.T) {
	t.Parallel()

	runEmpty := func(org string) ScanResult {
		t.Helper()
		source := Source{
			Config: Config{
				CollectorInstanceID: "ghcr-empty-org-test",
				Targets: []TargetConfig{{
					Provider:  oci.ProviderGHCR,
					Registry:  "ghcr.io",
					Org:       org,
					AuthMode:  oci.AuthModeCredentialed,
					SourceURI: "oci://ghcr.io/" + org,
				}},
			},
			ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) {
				t.Fatal("ClientFactory should not be called for empty org")
				return nil, nil
			}),
			RepositoryDiscoverer: RepositoryDiscovererFunc(func(context.Context, TargetConfig) (RepositoryDiscovery, error) {
				return RepositoryDiscovery{}, nil
			}),
			Clock: func() time.Time { return parityObservedAt },
		}
		res, ok, err := source.Next(context.Background())
		if err != nil || !ok {
			t.Fatalf("Next(%s) = (%t, %v)", org, ok, err)
		}
		return res
	}

	orgA := runEmpty("org-alpha")
	orgB := runEmpty("org-beta")
	if orgA.ScopeID != "oci-registry://ghcr.io/org-alpha" {
		t.Fatalf("orgA.ScopeID = %q", orgA.ScopeID)
	}
	if orgA.Generation.ID == orgB.Generation.ID {
		t.Fatalf("fallback generation IDs collided across distinct GHCR orgs: %q", orgA.Generation.ID)
	}
}
