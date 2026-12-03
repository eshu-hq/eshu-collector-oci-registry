// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ghcr

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// stubTokenTransport fakes the GHCR token endpoint (/token) and the
// registry endpoint (/v2/...) on ghcr.io so NewDistributionClient runs its
// full production path without network access.
type stubTokenTransport struct {
	token       string
	rawBody     string
	tokenStatus int
	tokenErr    error

	tokenCalls int
	sawService string
	sawScope   string
	sawUser    string
	sawPass    string
	sawAuth    string
}

func (s *stubTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if s.tokenErr != nil {
		return nil, s.tokenErr
	}
	if req.URL.Host == "ghcr.io" && strings.HasPrefix(req.URL.Path, "/token") {
		s.tokenCalls++
		user, pass, _ := req.BasicAuth()
		s.sawUser, s.sawPass = user, pass
		s.sawService = req.URL.Query().Get("service")
		s.sawScope = req.URL.Query().Get("scope")
		status := s.tokenStatus
		if status == 0 {
			status = http.StatusOK
		}
		body := s.rawBody
		if body == "" {
			if status == http.StatusOK {
				body = `{"token":"` + s.token + `"}`
			} else {
				body = `{"message":"denied"}`
			}
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	}
	s.sawAuth = req.Header.Get("Authorization")
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

// TestNewDistributionClientFetchesTokenAndPingsWithBearerAuth proves the
// constructor mints a pull token for the owner/image repository and the
// returned client authenticates registry calls with that bearer token.
func TestNewDistributionClientFetchesTokenAndPingsWithBearerAuth(t *testing.T) {
	t.Parallel()

	stub := &stubTokenTransport{token: "test-bearer-token"}
	client, err := NewDistributionClient(context.Background(), Config{
		Repository: "Owner/Image",
		Username:   "user",
		Password:   "pass",
		Client:     &http.Client{Transport: stub},
	})
	if err != nil {
		t.Fatalf("NewDistributionClient() error = %v", err)
	}
	if client == nil {
		t.Fatal("NewDistributionClient() = nil")
	}
	if stub.tokenCalls != 1 {
		t.Fatalf("tokenCalls = %d, want 1", stub.tokenCalls)
	}
	if stub.sawService != tokenService {
		t.Fatalf("service = %q, want %q", stub.sawService, tokenService)
	}
	if want := "repository:owner/image:pull"; stub.sawScope != want {
		t.Fatalf("scope = %q, want %q", stub.sawScope, want)
	}
	if stub.sawUser != "user" || stub.sawPass != "pass" {
		t.Fatalf("token BasicAuth = %q/%q, want user/pass", stub.sawUser, stub.sawPass)
	}
	if err := client.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if want := "Bearer test-bearer-token"; stub.sawAuth != want {
		t.Fatalf("registry Authorization = %q, want %q", stub.sawAuth, want)
	}
}

// TestNewDistributionClientRejectsInvalidRepository is the table-driven seam
// for the constructor's repository normalization failures: no token request
// leaves the process.
func TestNewDistributionClientRejectsInvalidRepository(t *testing.T) {
	t.Parallel()

	for _, repository := range []string{"", "image", "owner//image"} {
		stub := &stubTokenTransport{token: "unused"}
		if _, err := NewDistributionClient(context.Background(), Config{
			Repository: repository,
			Client:     &http.Client{Transport: stub},
		}); err == nil {
			t.Fatalf("NewDistributionClient(%q) error = nil", repository)
		}
		if stub.tokenCalls != 0 {
			t.Fatalf("NewDistributionClient(%q) made %d token calls, want 0", repository, stub.tokenCalls)
		}
	}
}

// TestNewDistributionClientPropagatesTokenFailures proves token-service
// denials, empty token payloads, and transport errors surface as
// constructor errors instead of anonymous clients.
func TestNewDistributionClientPropagatesTokenFailures(t *testing.T) {
	t.Parallel()

	transportErr := errors.New("dial denied for ghcr.io")
	cases := []struct {
		name string
		stub *stubTokenTransport
	}{
		{name: "denied", stub: &stubTokenTransport{tokenStatus: http.StatusForbidden}},
		{name: "empty token", stub: &stubTokenTransport{rawBody: `{}`}},
		{name: "transport error", stub: &stubTokenTransport{tokenErr: transportErr}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewDistributionClient(context.Background(), Config{
				Repository: "owner/image",
				Username:   "user",
				Password:   "pass",
				Client:     &http.Client{Transport: tc.stub},
			}); err == nil {
				t.Fatal("NewDistributionClient() error = nil, want token failure")
			}
		})
	}
}

// TestNewDistributionClientExchangesBearerTokenViaXAccessToken proves a
// configured BearerToken exchanges against ghcr.io/token using standard GitHub
// x-access-token basic auth when Username and Password are empty, while
// preserving explicit Username/Password credentials when set.
func TestNewDistributionClientExchangesBearerTokenViaXAccessToken(t *testing.T) {
	t.Parallel()

	t.Run("bearer token only", func(t *testing.T) {
		t.Parallel()

		stub := &stubTokenTransport{token: "minted-pull-token"}
		client, err := NewDistributionClient(context.Background(), Config{
			Repository:  "Example-Org/Service",
			BearerToken: "  ghs_synthetic_host_token  ",
			Client:      &http.Client{Transport: stub},
		})
		if err != nil {
			t.Fatalf("NewDistributionClient() error = %v", err)
		}
		if stub.tokenCalls != 1 {
			t.Fatalf("tokenCalls = %d, want 1", stub.tokenCalls)
		}
		if stub.sawUser != tokenExchangeUsername || stub.sawPass != "ghs_synthetic_host_token" {
			t.Fatalf("token BasicAuth = %q/%q, want %q/%q", stub.sawUser, stub.sawPass, tokenExchangeUsername, "ghs_synthetic_host_token")
		}
		if want := "repository:example-org/service:pull"; stub.sawScope != want {
			t.Fatalf("scope = %q, want %q", stub.sawScope, want)
		}
		if err := client.Ping(context.Background()); err != nil {
			t.Fatalf("Ping() error = %v", err)
		}
		if want := "Bearer minted-pull-token"; stub.sawAuth != want {
			t.Fatalf("registry Authorization = %q, want %q", stub.sawAuth, want)
		}
	})

	t.Run("explicit username and password win over bearer token", func(t *testing.T) {
		t.Parallel()

		stub := &stubTokenTransport{token: "minted-basic-token"}
		if _, err := NewDistributionClient(context.Background(), Config{
			Repository:  "example-org/service",
			Username:    "explicit-user",
			Password:    "explicit-pass",
			BearerToken: "ignored-bearer-token",
			Client:      &http.Client{Transport: stub},
		}); err != nil {
			t.Fatalf("NewDistributionClient() error = %v", err)
		}
		if stub.sawUser != "explicit-user" || stub.sawPass != "explicit-pass" {
			t.Fatalf("token BasicAuth = %q/%q, want explicit-user/explicit-pass", stub.sawUser, stub.sawPass)
		}
	})

	t.Run("password without username defaults to x-access-token", func(t *testing.T) {
		t.Parallel()

		stub := &stubTokenTransport{token: "minted-password-token"}
		if _, err := NewDistributionClient(context.Background(), Config{
			Repository: "example-org/service",
			Password:   "ghp_synthetic_password_only",
			Client:     &http.Client{Transport: stub},
		}); err != nil {
			t.Fatalf("NewDistributionClient() error = %v", err)
		}
		if stub.sawUser != tokenExchangeUsername || stub.sawPass != "ghp_synthetic_password_only" {
			t.Fatalf("token BasicAuth = %q/%q, want %q/%q", stub.sawUser, stub.sawPass, tokenExchangeUsername, "ghp_synthetic_password_only")
		}
	})
}

// TestRepositoryIdentityRejectsInvalidRepository covers the identity error
// passthrough when normalization fails.
func TestRepositoryIdentityRejectsInvalidRepository(t *testing.T) {
	t.Parallel()

	for _, repository := range []string{"", "image", "owner//image"} {
		if _, err := RepositoryIdentity(repository); err == nil {
			t.Fatalf("RepositoryIdentity(%q) error = nil", repository)
		}
	}
}
