// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ghcr

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDiscoverOrgPackagesPaginatesSortsDeduplicatesAndDecodesNames(t *testing.T) {
	t.Parallel()

	const syntheticToken = "ghs_synthetic_discovery_token"
	var requests atomic.Int64
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if got := r.Header.Get("Accept"); got != githubAcceptHeader {
			t.Errorf("Accept = %q, want %q", got, githubAcceptHeader)
		}
		if got := r.Header.Get("X-GitHub-Api-Version"); got != githubAPIVersionHeader {
			t.Errorf("X-GitHub-Api-Version = %q, want %q", got, githubAPIVersionHeader)
		}
		if got, want := r.Header.Get("Authorization"), "Bearer "+syntheticToken; got != want {
			t.Errorf("Authorization = %q, want %q", got, want)
		}
		if got := r.URL.Query().Get("package_type"); got != "container" {
			t.Errorf("package_type = %q, want container", got)
		}
		if got := r.URL.Query().Get("per_page"); got != "100" {
			t.Errorf("per_page = %q, want 100", got)
		}

		switch r.URL.Query().Get("page") {
		case "":
			if r.URL.Path != "/orgs/example-org/packages" {
				t.Errorf("page 1 path = %q, want /orgs/example-org/packages", r.URL.Path)
			}
			// Mirror GitHub's REST pagination link shape, including /organizations/<id>.
			w.Header().Set("Link", fmt.Sprintf(
				`<%s/organizations/42/packages?package_type=container&per_page=100&page=2>; rel="next", <%s/organizations/42/packages?package_type=container&per_page=100&page=2>; rel="last"`,
				server.URL, server.URL,
			))
			_, _ = w.Write([]byte(`[
				{"name":"Zeta"},
				{"name":"app%2Fworker"},
				{"name":""},
				{"name":"   "},
				{"name":"../escape"},
				{"name":"bad%ZZname"},
				{"name":"bad//seg"},
				{"name":"alpha"}
			]`))
		case "2":
			if r.URL.Path != "/organizations/42/packages" {
				t.Errorf("page 2 path = %q, want /organizations/42/packages", r.URL.Path)
			}
			w.Header().Set("Link", fmt.Sprintf(
				`<%s/organizations/42/packages?package_type=container&per_page=100&page=1>; rel="prev"`,
				server.URL,
			))
			_, _ = w.Write([]byte(`[
				{"name":"app/worker"},
				{"name":"App/API"},
				{"name":"alpha"},
				{"name":"beta"}
			]`))
		default:
			t.Errorf("unexpected page query %q", r.URL.RawQuery)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	repos, truncated, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
		Org:         " Example-Org ",
		APIBaseURL:  server.URL,
		BearerToken: "  " + syntheticToken + "  ",
		Password:    "fallback-password-should-not-be-used",
		Client:      server.Client(),
	})
	if err != nil {
		t.Fatalf("DiscoverOrgPackages() error = %v", err)
	}
	if truncated {
		t.Fatal("DiscoverOrgPackages() truncated = true, want false")
	}
	want := []string{
		"example-org/alpha",
		"example-org/app/api",
		"example-org/app/worker",
		"example-org/beta",
		"example-org/zeta",
	}
	if !slices.Equal(repos, want) {
		t.Fatalf("DiscoverOrgPackages() = %v, want %v", repos, want)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
}

func TestDiscoverOrgPackagesEmptyOrg(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	repos, truncated, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
		Org:        "example-org",
		APIBaseURL: server.URL,
		Client:     server.Client(),
	})
	if err != nil {
		t.Fatalf("DiscoverOrgPackages() error = %v", err)
	}
	if truncated {
		t.Fatal("truncated = true, want false")
	}
	if len(repos) != 0 {
		t.Fatalf("repos = %v, want empty", repos)
	}
}

func TestDiscoverOrgPackagesAuthFallbackAndAnonymous(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		cfg      DiscoverConfig
		wantAuth string
	}{
		{
			name:     "bearer preferred over password",
			cfg:      DiscoverConfig{Org: "example-org", BearerToken: "bearer-tok", Password: "pass-tok"},
			wantAuth: "Bearer bearer-tok",
		},
		{
			name:     "password fallback when bearer empty",
			cfg:      DiscoverConfig{Org: "example-org", Username: "octo", Password: "  pass-tok  "},
			wantAuth: "Bearer pass-tok",
		},
		{
			name:     "anonymous when neither set",
			cfg:      DiscoverConfig{Org: "example-org"},
			wantAuth: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var sawAuth string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sawAuth = r.Header.Get("Authorization")
				_, _ = w.Write([]byte(`[{"name":"svc"}]`))
			}))
			defer server.Close()

			cfg := tc.cfg
			cfg.APIBaseURL = server.URL
			cfg.Client = server.Client()
			repos, truncated, err := DiscoverOrgPackages(context.Background(), cfg)
			if err != nil {
				t.Fatalf("DiscoverOrgPackages() error = %v", err)
			}
			if truncated {
				t.Fatal("truncated = true, want false")
			}
			if !slices.Equal(repos, []string{"example-org/svc"}) {
				t.Fatalf("repos = %v, want [example-org/svc]", repos)
			}
			if sawAuth != tc.wantAuth {
				t.Fatalf("Authorization = %q, want %q", sawAuth, tc.wantAuth)
			}
		})
	}
}

func TestDiscoverOrgPackagesLimitTruncationMidPageAndPageBoundary(t *testing.T) {
	t.Parallel()

	t.Run("mid-page truncation sorts and slices without fetching next page", func(t *testing.T) {
		t.Parallel()

		var requests atomic.Int64
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			w.Header().Set("Link", fmt.Sprintf(`<%s/orgs/example-org/packages?package_type=container&per_page=100&page=2>; rel="next"`, server.URL))
			_, _ = w.Write([]byte(`[{"name":"charlie"},{"name":"alpha"},{"name":"bravo"}]`))
		}))
		defer server.Close()

		repos, truncated, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:        "example-org",
			APIBaseURL: server.URL,
			Client:     server.Client(),
			Limit:      2,
		})
		if err != nil {
			t.Fatalf("DiscoverOrgPackages() error = %v", err)
		}
		if !truncated {
			t.Fatal("truncated = false, want true")
		}
		if want := []string{"example-org/alpha", "example-org/bravo"}; !slices.Equal(repos, want) {
			t.Fatalf("repos = %v, want %v", repos, want)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("requests = %d, want 1", got)
		}
	})

	t.Run("page boundary with rel=next marks truncated without fetching page 2", func(t *testing.T) {
		t.Parallel()

		var requests atomic.Int64
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			w.Header().Set("Link", fmt.Sprintf(`<%s/orgs/example-org/packages?package_type=container&per_page=100&page=2>; rel="next"`, server.URL))
			_, _ = w.Write([]byte(`[{"name":"bravo"},{"name":"alpha"}]`))
		}))
		defer server.Close()

		repos, truncated, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:        "example-org",
			APIBaseURL: server.URL,
			Client:     server.Client(),
			Limit:      2,
		})
		if err != nil {
			t.Fatalf("DiscoverOrgPackages() error = %v", err)
		}
		if !truncated {
			t.Fatal("truncated = false, want true")
		}
		if want := []string{"example-org/alpha", "example-org/bravo"}; !slices.Equal(repos, want) {
			t.Fatalf("repos = %v, want %v", repos, want)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("requests = %d, want 1", got)
		}
	})

	t.Run("exact limit without rel=next is not truncated", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`[{"name":"bravo"},{"name":"alpha"}]`))
		}))
		defer server.Close()

		repos, truncated, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:        "example-org",
			APIBaseURL: server.URL,
			Client:     server.Client(),
			Limit:      2,
		})
		if err != nil {
			t.Fatalf("DiscoverOrgPackages() error = %v", err)
		}
		if truncated {
			t.Fatal("truncated = true, want false")
		}
		if want := []string{"example-org/alpha", "example-org/bravo"}; !slices.Equal(repos, want) {
			t.Fatalf("repos = %v, want %v", repos, want)
		}
	})

	t.Run("multi-page reaches limit mid second page", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "" {
				w.Header().Set("Link", `</orgs/example-org/packages?package_type=container&per_page=100&page=2>; rel="next"`)
				_, _ = w.Write([]byte(`[{"name":"delta"},{"name":"bravo"}]`))
				return
			}
			_, _ = w.Write([]byte(`[{"name":"charlie"},{"name":"alpha"}]`))
		}))
		defer server.Close()

		repos, truncated, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:        "example-org",
			APIBaseURL: server.URL,
			Client:     server.Client(),
			Limit:      3,
		})
		if err != nil {
			t.Fatalf("DiscoverOrgPackages() error = %v", err)
		}
		if !truncated {
			t.Fatal("truncated = false, want true")
		}
		if want := []string{"example-org/alpha", "example-org/bravo", "example-org/charlie"}; !slices.Equal(repos, want) {
			t.Fatalf("repos = %v, want %v", repos, want)
		}
	})
}

func TestDiscoverOrgPackagesPreservesBasePathAndDefaultAPIBaseURL(t *testing.T) {
	t.Parallel()

	t.Run("enterprise api base path prefix", func(t *testing.T) {
		t.Parallel()

		var sawPath string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawPath = r.URL.Path
			_, _ = w.Write([]byte(`[{"name":"svc"}]`))
		}))
		defer server.Close()

		repos, truncated, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:        "example-org",
			APIBaseURL: server.URL + "/api/v3/",
			Client:     server.Client(),
		})
		if err != nil {
			t.Fatalf("DiscoverOrgPackages() error = %v", err)
		}
		if truncated {
			t.Fatal("truncated = true, want false")
		}
		if sawPath != "/api/v3/orgs/example-org/packages" {
			t.Fatalf("path = %q, want /api/v3/orgs/example-org/packages", sawPath)
		}
		if !slices.Equal(repos, []string{"example-org/svc"}) {
			t.Fatalf("repos = %v, want [example-org/svc]", repos)
		}
	})

	t.Run("default APIBaseURL targets api.github.com over https", func(t *testing.T) {
		t.Parallel()

		var sawURL string
		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			sawURL = req.URL.String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`[{"name":"svc"}]`)),
				Request:    req,
			}, nil
		})
		repos, truncated, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:    "example-org",
			Client: &http.Client{Transport: transport},
		})
		if err != nil {
			t.Fatalf("DiscoverOrgPackages() error = %v", err)
		}
		if truncated {
			t.Fatal("truncated = true, want false")
		}
		wantURL := DefaultAPIBaseURL + "/orgs/example-org/packages?package_type=container&per_page=100"
		if sawURL != wantURL {
			t.Fatalf("URL = %q, want %q", sawURL, wantURL)
		}
		if !slices.Equal(repos, []string{"example-org/svc"}) {
			t.Fatalf("repos = %v, want [example-org/svc]", repos)
		}
	})
}

func TestDiscoverOrgPackagesGuardsCyclesAndMaxPages(t *testing.T) {
	t.Parallel()

	t.Run("cycle stops pagination as truncated", func(t *testing.T) {
		t.Parallel()

		var requests atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.URL.Query().Get("page") == "" {
				w.Header().Set("Link", `</orgs/example-org/packages?package_type=container&per_page=100&page=2>; rel="next"`)
				_, _ = w.Write([]byte(`[{"name":"a"}]`))
				return
			}
			w.Header().Set("Link", `</orgs/example-org/packages?package_type=container&per_page=100>; rel="next"`)
			_, _ = w.Write([]byte(`[{"name":"b"}]`))
		}))
		defer server.Close()

		repos, truncated, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:        "example-org",
			APIBaseURL: server.URL,
			Client:     server.Client(),
			Limit:      10,
		})
		if err != nil {
			t.Fatalf("DiscoverOrgPackages() error = %v", err)
		}
		if !truncated {
			t.Fatal("truncated = false, want true on cycle")
		}
		if want := []string{"example-org/a", "example-org/b"}; !slices.Equal(repos, want) {
			t.Fatalf("repos = %v, want %v", repos, want)
		}
		if got := requests.Load(); got != 2 {
			t.Fatalf("requests = %d, want 2", got)
		}
	})

	t.Run("max page guard stops runaway server", func(t *testing.T) {
		t.Parallel()

		var requests atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := requests.Add(1)
			w.Header().Set("Link", fmt.Sprintf(
				`</orgs/example-org/packages?package_type=container&per_page=100&page=%d>; rel="next"`,
				n+1,
			))
			_, _ = fmt.Fprintf(w, `[{"name":"pkg-%03d"}]`, n)
		}))
		defer server.Close()

		repos, truncated, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:        "example-org",
			APIBaseURL: server.URL,
			Client:     server.Client(),
			Limit:      500,
		})
		if err != nil {
			t.Fatalf("DiscoverOrgPackages() error = %v", err)
		}
		if !truncated {
			t.Fatal("truncated = false, want true when max pages reached")
		}
		if len(repos) != maxDiscoverPages {
			t.Fatalf("len(repos) = %d, want %d", len(repos), maxDiscoverPages)
		}
		if got := requests.Load(); got != int64(maxDiscoverPages) {
			t.Fatalf("requests = %d, want %d", got, maxDiscoverPages)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
