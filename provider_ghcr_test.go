// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
)

func TestProviderFactoryDiscoverRepositoriesGHCRPaginatesAndTruncates(t *testing.T) {
	t.Parallel()

	const syntheticToken = "ghs_synthetic_provider_token"
	var pageCalls atomic.Int32
	var apiServer *httptest.Server
	apiServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pageCalls.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer "+syntheticToken {
			t.Errorf("Authorization = %q, want Bearer %s", got, syntheticToken)
		}
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", fmt.Sprintf(`<%s/orgs/example-org/packages?package_type=container&per_page=100&page=2>; rel="next"`, apiServer.URL))
			_, _ = w.Write([]byte(`[{"name":"z-service"},{"name":"a-service"}]`))
			return
		}
		_, _ = w.Write([]byte(`[{"name":"m-service"},{"name":"b-service"}]`))
	}))
	t.Cleanup(apiServer.Close)

	target := runtime.TargetConfig{
		Provider:             oci.ProviderGHCR,
		Registry:             "ghcr.io",
		Org:                  "example-org",
		APIBaseURL:           apiServer.URL,
		BearerToken:          syntheticToken,
		RepositoryLimit:      3,
		DiscoverRepositories: true,
	}

	discovery, err := (providerFactory{httpClient: apiServer.Client()}).DiscoverRepositories(context.Background(), target)
	if err != nil {
		t.Fatalf("DiscoverRepositories() error = %v", err)
	}
	if !discovery.Truncated {
		t.Fatal("Truncated = false, want true when org exceeds RepositoryLimit")
	}
	if discovery.Client != nil {
		t.Fatal("Client != nil, want nil so each worker mints a repository-scoped GHCR pull token")
	}
	want := []string{"example-org/a-service", "example-org/b-service", "example-org/m-service"}
	if !slices.Equal(discovery.Repositories, want) {
		t.Fatalf("Repositories = %v, want %v", discovery.Repositories, want)
	}
	if pageCalls.Load() != 2 {
		t.Fatalf("GitHub API page calls = %d, want 2", pageCalls.Load())
	}
}

func TestProviderFactoryDiscoverRepositoriesGHCREmptyAndErrors(t *testing.T) {
	t.Parallel()

	t.Run("empty org returns 0 repositories cleanly", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`[]`))
		}))
		t.Cleanup(server.Close)

		discovery, err := (providerFactory{httpClient: server.Client()}).DiscoverRepositories(context.Background(), runtime.TargetConfig{
			Provider:             oci.ProviderGHCR,
			Registry:             "ghcr.io",
			Org:                  "example-org",
			APIBaseURL:           server.URL,
			BearerToken:          "ghs_empty_org_token",
			RepositoryLimit:      500,
			DiscoverRepositories: true,
		})
		if err != nil {
			t.Fatalf("DiscoverRepositories() error = %v", err)
		}
		if len(discovery.Repositories) != 0 || discovery.Truncated || discovery.Client != nil {
			t.Fatalf("discovery = %+v, want empty non-truncated discovery with nil client", discovery)
		}
	})

	t.Run("403 forbidden maps to RegistryFailureAuthDenied without leaking token", func(t *testing.T) {
		t.Parallel()
		const secret = "ghs_secret_provider_403_canary"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration ` + secret + `"}`))
		}))
		t.Cleanup(server.Close)

		_, err := (providerFactory{httpClient: server.Client()}).DiscoverRepositories(context.Background(), runtime.TargetConfig{
			Provider:             oci.ProviderGHCR,
			Registry:             "ghcr.io",
			Org:                  "example-org",
			APIBaseURL:           server.URL,
			BearerToken:          secret,
			RepositoryLimit:      500,
			DiscoverRepositories: true,
		})
		if err == nil {
			t.Fatal("DiscoverRepositories() error = nil, want auth_denied")
		}
		var regErr regfail.RegistryFailure
		if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureAuthDenied {
			t.Fatalf("error = %v, want RegistryFailureAuthDenied", err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked secret: %q", err.Error())
		}
	})

	t.Run("TLS client error fails loudly", func(t *testing.T) {
		t.Parallel()
		_, err := (providerFactory{}).DiscoverRepositories(context.Background(), runtime.TargetConfig{
			Provider: oci.ProviderGHCR,
			Org:      "example-org",
			TLS:      runtime.TLSConfig{CACertPath: filepath.Join(t.TempDir(), "missing.pem")},
		})
		if err == nil || !strings.Contains(err.Error(), "resolve OCI registry TLS client") {
			t.Fatalf("TLS error = %v", err)
		}
	})
}

func TestProviderFactoryClientGHCRPassesBearerTokenToTokenExchange(t *testing.T) {
	t.Parallel()

	const syntheticToken = "ghs_synthetic_exchange_token"
	var sawUser, sawPass, sawScope string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "ghcr.io" && req.URL.Path == "/token" {
			sawUser, sawPass, _ = req.BasicAuth()
			sawScope = req.URL.Query().Get("scope")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"token":"minted-pull-token"}`)),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	})

	client, err := (providerFactory{httpClient: &http.Client{Transport: rt}}).Client(context.Background(), runtime.TargetConfig{
		Provider:    oci.ProviderGHCR,
		Registry:    "ghcr.io",
		Repository:  "example-org/api",
		BearerToken: syntheticToken,
	})
	if err != nil {
		t.Fatalf("Client() error = %v", err)
	}
	if client == nil {
		t.Fatal("Client() = nil")
	}
	if sawUser != "x-access-token" || sawPass != syntheticToken {
		t.Fatalf("token BasicAuth = %q/%q, want x-access-token/%s", sawUser, sawPass, syntheticToken)
	}
	if sawScope != "repository:example-org/api:pull" {
		t.Fatalf("token scope = %q, want repository:example-org/api:pull", sawScope)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
