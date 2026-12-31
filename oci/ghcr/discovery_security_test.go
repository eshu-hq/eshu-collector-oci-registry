// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ghcr

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-sdk/collector/transport"
)

func TestDiscoverOrgPackagesClassifiesHTTPErrorsWithoutLeakingSecrets(t *testing.T) {
	t.Parallel()

	const (
		secretToken = "ghs_secret_do_not_leak_999"
		secretBody  = "raw-upstream-secret-body-marker"
	)

	cases := []struct {
		name           string
		status         int
		retryAfter     string
		wantRegClass   string
		wantHTTPXClass transport.FailureClass
		wantTerminal   bool
		wantRetryAfter time.Duration
	}{
		{
			name:           "401 unauthorized",
			status:         http.StatusUnauthorized,
			wantRegClass:   regfail.RegistryFailureAuthDenied,
			wantHTTPXClass: transport.FailureAuthDenied,
			wantTerminal:   true,
		},
		{
			name:           "403 forbidden",
			status:         http.StatusForbidden,
			wantRegClass:   regfail.RegistryFailureAuthDenied,
			wantHTTPXClass: transport.FailureAuthDenied,
			wantTerminal:   true,
		},
		{
			name:           "404 not found",
			status:         http.StatusNotFound,
			wantRegClass:   regfail.RegistryFailureNotFound,
			wantHTTPXClass: transport.FailureNotFound,
			wantTerminal:   true,
		},
		{
			name:           "429 rate limited with Retry-After",
			status:         http.StatusTooManyRequests,
			retryAfter:     "45",
			wantRegClass:   regfail.RegistryFailureRateLimited,
			wantHTTPXClass: transport.FailureRateLimited,
			wantTerminal:   false,
			wantRetryAfter: 45 * time.Second,
		},
		{
			name:           "500 server error",
			status:         http.StatusInternalServerError,
			wantRegClass:   regfail.RegistryFailureRetryable,
			wantHTTPXClass: transport.FailureRetryable,
			wantTerminal:   false,
		},
		{
			name:           "400 bad request terminal",
			status:         http.StatusBadRequest,
			wantRegClass:   regfail.RegistryFailureTerminal,
			wantHTTPXClass: transport.FailureTerminal,
			wantTerminal:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"message":"` + secretBody + `","token":"` + secretToken + `"}`))
			}))
			defer server.Close()

			_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
				Org:         "example-org",
				APIBaseURL:  server.URL,
				BearerToken: secretToken,
				Client:      server.Client(),
			})
			if err == nil {
				t.Fatal("DiscoverOrgPackages() error = nil, want HTTP failure")
			}

			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) {
				t.Fatalf("error %T does not wrap regfail.RegistryFailure", err)
			}
			if got := regErr.FailureClass(); got != tc.wantRegClass {
				t.Fatalf("RegistryFailure.FailureClass() = %q, want %q", got, tc.wantRegClass)
			}

			var httpErr transport.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error %T does not wrap transport.HTTPError", err)
			}
			if httpErr.StatusCode != tc.status {
				t.Fatalf("HTTPError.StatusCode = %d, want %d", httpErr.StatusCode, tc.status)
			}
			if httpErr.Operation != discoverOperation {
				t.Fatalf("HTTPError.Operation = %q, want %q", httpErr.Operation, discoverOperation)
			}
			if httpErr.RetryAfterDelay() != tc.wantRetryAfter {
				t.Fatalf("RetryAfterDelay() = %v, want %v", httpErr.RetryAfterDelay(), tc.wantRetryAfter)
			}

			classified := transport.ClassifyProviderFailure("ghcr", err, transport.StatusPolicy{}, transport.FailureRetryable)
			if got := classified.FailureClass(); got != string(tc.wantHTTPXClass) {
				t.Fatalf("ClassifyProviderFailure().FailureClass() = %q, want %q", got, tc.wantHTTPXClass)
			}
			if classified.TerminalFailure() != tc.wantTerminal {
				t.Fatalf("ClassifyProviderFailure().TerminalFailure() = %t, want %t", classified.TerminalFailure(), tc.wantTerminal)
			}
			assertErrorDoesNotLeak(t, err, secretToken, secretBody, "Authorization")
		})
	}
}

func TestDiscoverOrgPackagesValidatesConfigAndBaseURL(t *testing.T) {
	t.Parallel()

	invalidURLs := []string{
		"http://api.github.com",
		"http://10.0.0.1/api/v3",
		"ftp://api.github.com",
		"https://user:secret@api.github.com",
		"https://api.github.com?foo=bar",
		"https://api.github.com#frag",
		"://bad-url",
	}
	for _, rawURL := range invalidURLs {
		_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:        "example-org",
			APIBaseURL: rawURL,
		})
		if err == nil {
			t.Fatalf("DiscoverOrgPackages(APIBaseURL=%q) error = nil", rawURL)
		}
		assertErrorDoesNotLeak(t, err, "secret")
	}

	if _, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{Org: "bad/org"}); err == nil {
		t.Fatal("DiscoverOrgPackages(Org=bad/org) error = nil")
	}

	// Verify loopback hosts are permitted over plain HTTP for local tests.
	for _, host := range []string{"127.0.0.1", "localhost", "LOCALHOST", "::1"} {
		if !oci.IsLoopbackHost(host) {
			t.Fatalf("oci.IsLoopbackHost(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"api.github.com", "10.0.0.1", "example.com", ""} {
		if oci.IsLoopbackHost(host) {
			t.Fatalf("oci.IsLoopbackHost(%q) = true, want false", host)
		}
	}
}

func TestDiscoverOrgPackagesRefusesCrossOriginAndUnsafeLinks(t *testing.T) {
	t.Parallel()

	const secretToken = "ghs_secret_link_token"
	var outsideRequests atomic.Int64
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		outsideRequests.Add(1)
		_, _ = w.Write([]byte(`[{"name":"leaked"}]`))
	}))
	defer outside.Close()

	cases := []struct {
		name string
		link string
	}{
		{name: "different port on loopback", link: `<` + outside.URL + `/orgs/example-org/packages?page=2>; rel="next"`},
		{name: "different host", link: `<https://evil.example/orgs/example-org/packages?page=2>; rel="next"`},
		{name: "scheme mismatch", link: `<https://127.0.0.1/orgs/example-org/packages?page=2>; rel="next"`},
		{name: "protocol relative", link: `<//evil.example/orgs/example-org/packages?page=2>; rel="next"`},
		{name: "userinfo in link", link: `<http://user:pass@127.0.0.1/orgs/example-org/packages?page=2>; rel="next"`},
		{name: "fragment in link", link: `</orgs/example-org/packages?page=2#frag>; rel="next"`},
		{name: "malformed header", link: `not-a-valid-link; rel="next"`},
		{name: "unclosed angle", link: `</orgs/example-org/packages?page=2; rel="next"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Link", tc.link)
				_, _ = w.Write([]byte(`[{"name":"svc"}]`))
			}))
			defer server.Close()

			_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
				Org:         "example-org",
				APIBaseURL:  server.URL,
				BearerToken: secretToken,
				Client:      server.Client(),
			})
			if err == nil {
				t.Fatalf("DiscoverOrgPackages(%s) error = nil, want refusal", tc.name)
			}
			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureTerminal {
				t.Fatalf("DiscoverOrgPackages(%s) err = %v, want terminal RegistryFailure", tc.name, err)
			}
			assertErrorDoesNotLeak(t, err, secretToken, "evil.example", "user:pass")
		})
	}

	if got := outsideRequests.Load(); got != 0 {
		t.Fatalf("outside server received %d requests, want 0", got)
	}
}

func TestDiscoverOrgPackagesRedirectPolicy(t *testing.T) {
	t.Parallel()

	const secretToken = "ghs_secret_redirect_token"

	t.Run("same-origin redirect keeps auth and does not mutate caller client", func(t *testing.T) {
		t.Parallel()

		var sawRedirectAuth, sawRedirectVersion string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/orgs/example-org/packages":
				http.Redirect(w, r, "/organizations/99/packages?package_type=container&per_page=100", http.StatusFound)
			case "/organizations/99/packages":
				sawRedirectAuth = r.Header.Get("Authorization")
				sawRedirectVersion = r.Header.Get("X-GitHub-Api-Version")
				_, _ = w.Write([]byte(`[{"name":"svc"}]`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		callerClient := &http.Client{}
		repos, truncated, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:         "example-org",
			APIBaseURL:  server.URL,
			BearerToken: secretToken,
			Client:      callerClient,
		})
		if err != nil {
			t.Fatalf("DiscoverOrgPackages() error = %v", err)
		}
		if truncated {
			t.Fatal("truncated = true, want false")
		}
		if !slices.Equal(repos, []string{"example-org/svc"}) {
			t.Fatalf("repos = %v, want [example-org/svc]", repos)
		}
		if want := "Bearer " + secretToken; sawRedirectAuth != want {
			t.Fatalf("redirect Authorization = %q, want %q", sawRedirectAuth, want)
		}
		if sawRedirectVersion != githubAPIVersionHeader {
			t.Fatalf("redirect X-GitHub-Api-Version = %q, want %q", sawRedirectVersion, githubAPIVersionHeader)
		}
		if callerClient.CheckRedirect != nil {
			t.Fatal("DiscoverOrgPackages mutated caller http.Client.CheckRedirect")
		}
	})

	t.Run("cross-origin redirect refused without reaching target", func(t *testing.T) {
		t.Parallel()

		var targetRequests atomic.Int64
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetRequests.Add(1)
			_, _ = w.Write([]byte(`[{"name":"stolen"}]`))
		}))
		defer target.Close()

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/orgs/example-org/packages", http.StatusFound)
		}))
		defer origin.Close()

		_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:         "example-org",
			APIBaseURL:  origin.URL,
			BearerToken: secretToken,
			Client:      origin.Client(),
		})
		if err == nil {
			t.Fatal("DiscoverOrgPackages() error = nil, want cross-origin redirect refusal")
		}
		if !errors.Is(err, errCrossOriginRedirect) {
			t.Fatalf("error = %v, want errors.Is(errCrossOriginRedirect)", err)
		}
		var regErr regfail.RegistryFailure
		if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureTerminal {
			t.Fatalf("error = %v, want terminal RegistryFailure", err)
		}
		if got := targetRequests.Load(); got != 0 {
			t.Fatalf("cross-origin redirect target received %d requests, want 0", got)
		}
		assertErrorDoesNotLeak(t, err, secretToken, target.URL)
	})

	t.Run("excessive redirects refused", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/orgs/example-org/packages?loop=1", http.StatusFound)
		}))
		defer server.Close()

		_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:        "example-org",
			APIBaseURL: server.URL,
			Client:     server.Client(),
		})
		if !errors.Is(err, errTooManyRedirects) {
			t.Fatalf("error = %v, want errTooManyRedirects", err)
		}
	})
}

func TestDiscoverOrgPackagesDecodeAndTransportErrors(t *testing.T) {
	t.Parallel()

	const secretToken = "ghs_secret_transport_token"

	t.Run("malformed JSON and trailing content", func(t *testing.T) {
		t.Parallel()

		for _, body := range []string{`not-json`, `{"name":"object"}`, `[{"name":"a"}] trailing`, `[{"name":"a"}] [{"name":"b"}]`} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
				Org:         "example-org",
				APIBaseURL:  server.URL,
				BearerToken: secretToken,
				Client:      server.Client(),
			})
			server.Close()
			if err == nil {
				t.Fatalf("body %q: error = nil, want decode error", body)
			}
			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureTerminal {
				t.Fatalf("body %q: err = %v, want terminal RegistryFailure", body, err)
			}
			assertErrorDoesNotLeak(t, err, secretToken, body)
		}
	})

	t.Run("unexpected EOF during body read is retryable", func(t *testing.T) {
		t.Parallel()

		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(errReader{err: io.ErrUnexpectedEOF}),
				Request:    req,
			}, nil
		})
		_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:         "example-org",
			BearerToken: secretToken,
			Client:      &http.Client{Transport: rt},
		})
		var regErr regfail.RegistryFailure
		if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureRetryable {
			t.Fatalf("err = %v, want retryable RegistryFailure", err)
		}
		assertErrorDoesNotLeak(t, err, secretToken)
	})

	t.Run("transport failure and canceled context", func(t *testing.T) {
		t.Parallel()

		rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp refused")
		})
		_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:         "example-org",
			BearerToken: secretToken,
			Client:      &http.Client{Transport: rt},
		})
		var regErr regfail.RegistryFailure
		if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureRetryable {
			t.Fatalf("transport err = %v, want retryable RegistryFailure", err)
		}
		assertErrorDoesNotLeak(t, err, secretToken)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err = DiscoverOrgPackages(ctx, DiscoverConfig{
			Org:    "example-org",
			Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) { return nil, req.Context().Err() })},
		})
		if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureCanceled {
			t.Fatalf("canceled err = %v, want canceled RegistryFailure", err)
		}
	})

	t.Run("oversized page maps to terminal ErrResponseTooLarge", func(t *testing.T) {
		t.Parallel()
		const secret = "ghs_oversized_secret_token"
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := io.MultiReader(strings.NewReader(`[{"name":"`), io.LimitReader(repeatByteReader('a'), maxDiscoverPageBytes+16))
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body), Request: req}, nil
		})}
		_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org: "example-org", APIBaseURL: "https://api.github.com", BearerToken: secret, Client: client,
		})
		var regErr regfail.RegistryFailure
		if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureTerminal || !errors.Is(err, transport.ErrResponseTooLarge) {
			t.Fatalf("oversized err = %v, want terminal ErrResponseTooLarge", err)
		}
		assertErrorDoesNotLeak(t, err, secret)
	})

	t.Run("sameOrigin handles default and explicit ports", func(t *testing.T) {
		t.Parallel()

		a, _ := url.Parse("https://api.github.com")
		b, _ := url.Parse("https://API.GITHUB.COM:443/organizations/1/packages")
		c, _ := url.Parse("https://api.github.com:8443/organizations/1/packages")
		d, _ := url.Parse("http://api.github.com/organizations/1/packages")
		if !sameOrigin(a, b) {
			t.Fatal("sameOrigin(https default, https:443) = false, want true")
		}
		if sameOrigin(a, c) {
			t.Fatal("sameOrigin(https:443, https:8443) = true, want false")
		}
		if sameOrigin(a, d) {
			t.Fatal("sameOrigin(https, http) = true, want false")
		}
		if sameOrigin(nil, a) {
			t.Fatal("sameOrigin(nil, a) = true, want false")
		}
	})
}

type errReader struct {
	err error
}

func (e errReader) Read(_ []byte) (int, error) {
	return 0, e.err
}

type repeatByteReader byte

func (r repeatByteReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(r)
	}
	return len(p), nil
}

func assertErrorDoesNotLeak(t *testing.T, err error, forbidden ...string) {
	t.Helper()
	msg := err.Error()
	for _, needle := range forbidden {
		if needle != "" && strings.Contains(msg, needle) {
			t.Fatalf("error %q leaked forbidden substring %q", msg, needle)
		}
	}
	if unwrapped := errors.Unwrap(err); unwrapped != nil {
		unwrappedMsg := unwrapped.Error()
		for _, needle := range forbidden {
			if needle != "" && strings.Contains(unwrappedMsg, needle) {
				t.Fatalf("unwrapped error %q leaked forbidden substring %q", unwrappedMsg, needle)
			}
		}
	}
}
