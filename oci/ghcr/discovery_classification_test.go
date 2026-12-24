// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ghcr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-sdk/collector/transport"
)

func TestDiscoverOrgPackagesHTTPStatusClassificationAndDetails(t *testing.T) {
	t.Parallel()

	const (
		org            = "private-org-canary"
		secretToken    = "ghp_secret_discovery_canary_43"
		secretPassword = "ghp_secret_password_canary_43"
		secretBody     = "upstream-body-canary-for-private-org-canary"
	)

	cases := []struct {
		name           string
		status         int
		retryAfter     string
		wantClass      string
		wantRetryAfter time.Duration
	}{
		{
			name:      "400 rejected token type maps to terminal",
			status:    http.StatusBadRequest,
			wantClass: regfail.RegistryFailureTerminal,
		},
		{
			name:      "401 unauthorized maps to auth_denied",
			status:    http.StatusUnauthorized,
			wantClass: regfail.RegistryFailureAuthDenied,
		},
		{
			name:      "403 missing packages:read maps to auth_denied",
			status:    http.StatusForbidden,
			wantClass: regfail.RegistryFailureAuthDenied,
		},
		{
			name:      "404 unknown org maps to not_found",
			status:    http.StatusNotFound,
			wantClass: regfail.RegistryFailureNotFound,
		},
		{
			name:           "429 throttled maps to rate_limited with Retry-After",
			status:         http.StatusTooManyRequests,
			retryAfter:     "45",
			wantClass:      regfail.RegistryFailureRateLimited,
			wantRetryAfter: 45 * time.Second,
		},
		{
			name:      "500 internal error maps to retryable",
			status:    http.StatusInternalServerError,
			wantClass: regfail.RegistryFailureRetryable,
		},
		{
			name:      "503 unavailable maps to retryable",
			status:    http.StatusServiceUnavailable,
			wantClass: regfail.RegistryFailureRetryable,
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
				_, _ = fmt.Fprintf(w, `{"message":%q,"org":%q,"token":%q}`, secretBody, org, secretToken)
			}))
			defer server.Close()

			_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
				Org:         org,
				APIBaseURL:  server.URL,
				BearerToken: secretToken,
				Password:    secretPassword,
				Client:      server.Client(),
			})
			if err == nil {
				t.Fatal("DiscoverOrgPackages() error = nil, want HTTP failure")
			}

			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) {
				t.Fatalf("error %T does not wrap regfail.RegistryFailure", err)
			}
			if got := regErr.FailureClass(); got != tc.wantClass {
				t.Fatalf("FailureClass() = %q, want %q", got, tc.wantClass)
			}
			wantDetails := fmt.Sprintf("provider=ghcr operation=%s status_code=%d", discoverOperation, tc.status)
			if got := regErr.FailureDetails(); got != wantDetails {
				t.Fatalf("FailureDetails() = %q, want %q", got, wantDetails)
			}

			var httpErr transport.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error %T does not wrap transport.HTTPError", err)
			}
			if httpErr.Provider != "ghcr" || httpErr.Operation != discoverOperation || httpErr.StatusCode != tc.status {
				t.Fatalf("HTTPError = {Provider:%q Operation:%q StatusCode:%d}, want {ghcr %s %d}",
					httpErr.Provider, httpErr.Operation, httpErr.StatusCode, discoverOperation, tc.status)
			}
			if httpErr.RetryAfterDelay() != tc.wantRetryAfter {
				t.Fatalf("RetryAfterDelay() = %v, want %v", httpErr.RetryAfterDelay(), tc.wantRetryAfter)
			}

			assertDiscoveryFailureNoLeak(t, err, regErr,
				secretToken, secretPassword, secretBody, org, server.URL, server.Listener.Addr().String(), "Authorization",
			)
		})
	}
}

func TestDiscoverOrgPackagesTerminalFailurePreservesOperationWithoutLeaks(t *testing.T) {
	t.Parallel()

	const (
		org         = "private-org-canary"
		secretToken = "ghs_secret_terminal_canary_43"
	)

	t.Run("cross-origin redirect preserves operation", func(t *testing.T) {
		t.Parallel()

		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`[]`))
		}))
		defer target.Close()

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/orgs/"+org+"/packages", http.StatusFound)
		}))
		defer origin.Close()

		_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:         org,
			APIBaseURL:  origin.URL,
			BearerToken: secretToken,
			Client:      origin.Client(),
		})
		assertTerminalDiscoverFailure(t, err, errCrossOriginRedirect, secretToken, org, origin.URL, target.URL)
	})

	t.Run("unsafe redirect userinfo preserves operation", func(t *testing.T) {
		t.Parallel()

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://user:pass@"+r.Host+"/orgs/"+org+"/packages")
			w.WriteHeader(http.StatusFound)
		}))
		defer origin.Close()

		_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:         org,
			APIBaseURL:  origin.URL,
			BearerToken: secretToken,
			Client:      origin.Client(),
		})
		assertTerminalDiscoverFailure(t, err, errUnsafeRedirect, secretToken, org, origin.URL, "user:pass")
	})

	t.Run("excessive redirects preserve operation", func(t *testing.T) {
		t.Parallel()

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/orgs/"+org+"/packages?loop=1", http.StatusFound)
		}))
		defer origin.Close()

		_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:         org,
			APIBaseURL:  origin.URL,
			BearerToken: secretToken,
			Client:      origin.Client(),
		})
		assertTerminalDiscoverFailure(t, err, errTooManyRedirects, secretToken, org, origin.URL)
	})

	t.Run("malformed and cross-origin Link headers preserve operation", func(t *testing.T) {
		t.Parallel()

		linkCases := []struct {
			name      string
			link      string
			wantCause error
		}{
			{
				name:      "malformed header",
				link:      `not-a-valid-link; rel="next"`,
				wantCause: errInvalidLinkHeader,
			},
			{
				name:      "cross-origin link",
				link:      `<https://evil.example/orgs/` + org + `/packages?page=2>; rel="next"`,
				wantCause: errCrossOriginLink,
			},
			{
				name:      "unsafe fragment link",
				link:      `</orgs/` + org + `/packages?page=2#frag>; rel="next"`,
				wantCause: errUnsafeLink,
			},
		}

		for _, tc := range linkCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Link", tc.link)
					_, _ = w.Write([]byte(`[{"name":"svc"}]`))
				}))
				defer server.Close()

				_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
					Org:         org,
					APIBaseURL:  server.URL,
					BearerToken: secretToken,
					Client:      server.Client(),
				})
				assertTerminalDiscoverFailure(t, err, tc.wantCause, secretToken, org, server.URL, "evil.example")
			})
		}
	})

	t.Run("request build error preserves operation", func(t *testing.T) {
		t.Parallel()

		cause := errors.New("build ghcr discovery request failed")
		err := terminalDiscoverFailure(cause)
		assertTerminalDiscoverFailure(t, err, cause, secretToken, org)
	})

	t.Run("malformed JSON decode preserves operation without double wrapping", func(t *testing.T) {
		t.Parallel()

		const badBody = `{"secret":"` + secretToken + `","org":"` + org + `"}`
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(badBody))
		}))
		defer server.Close()

		_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
			Org:         org,
			APIBaseURL:  server.URL,
			BearerToken: secretToken,
			Client:      server.Client(),
		})
		assertTerminalDiscoverFailure(t, err, nil, secretToken, org, server.URL, badBody)
	})
}

func TestDiscoverOrgPackagesTransportFailurePreservesOperationWithoutLeaks(t *testing.T) {
	t.Parallel()

	const (
		org         = "private-org-canary"
		secretToken = "ghs_secret_transport_canary_43"
	)

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("dial tcp failed for %s", req.URL.String())
	})
	_, _, err := DiscoverOrgPackages(context.Background(), DiscoverConfig{
		Org:         org,
		APIBaseURL:  "https://api.github.com",
		BearerToken: secretToken,
		Client:      &http.Client{Transport: rt},
	})
	if err == nil {
		t.Fatal("DiscoverOrgPackages() error = nil, want transport failure")
	}

	var regErr regfail.RegistryFailure
	if !errors.As(err, &regErr) {
		t.Fatalf("error %T does not wrap regfail.RegistryFailure", err)
	}
	if got := regErr.FailureClass(); got != regfail.RegistryFailureRetryable {
		t.Fatalf("FailureClass() = %q, want %q", got, regfail.RegistryFailureRetryable)
	}
	wantDetails := "provider=ghcr operation=" + discoverOperation
	if got := regErr.FailureDetails(); got != wantDetails {
		t.Fatalf("FailureDetails() = %q, want %q", got, wantDetails)
	}

	var httpErr transport.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error %T does not wrap transport.HTTPError", err)
	}
	var inner transport.HTTPError
	if errors.As(errors.Unwrap(httpErr), &inner) {
		t.Fatalf("HTTPError double-wrapped inner transport.HTTPError: %+v", inner)
	}
	if httpErr.Provider != "ghcr" || httpErr.Operation != discoverOperation || httpErr.StatusCode != 0 {
		t.Fatalf("HTTPError = {Provider:%q Operation:%q StatusCode:%d}, want {ghcr %s 0}",
			httpErr.Provider, httpErr.Operation, httpErr.StatusCode, discoverOperation)
	}
	assertDiscoveryFailureNoLeak(t, err, regErr, secretToken, org, "api.github.com")

	// Also confirm unexpected EOF during body read preserves operation.
	eofClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(errReader{err: io.ErrUnexpectedEOF}),
			Request:    req,
		}, nil
	})}
	_, _, err = DiscoverOrgPackages(context.Background(), DiscoverConfig{
		Org:         org,
		APIBaseURL:  "https://api.github.com",
		BearerToken: secretToken,
		Client:      eofClient,
	})
	if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureRetryable || regErr.FailureDetails() != wantDetails {
		t.Fatalf("EOF err = %v (details=%q), want retryable %q", err, regErr.FailureDetails(), wantDetails)
	}
	if !errors.As(err, &httpErr) || httpErr.Operation != discoverOperation || httpErr.StatusCode != 0 {
		t.Fatalf("EOF HTTPError = %+v, want operation=%s status=0", httpErr, discoverOperation)
	}
	assertDiscoveryFailureNoLeak(t, err, regErr, secretToken, org, "api.github.com")
}

func assertTerminalDiscoverFailure(t *testing.T, err error, wantCause error, forbidden ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("error = nil, want terminal discovery failure")
	}
	var regErr regfail.RegistryFailure
	if !errors.As(err, &regErr) {
		t.Fatalf("error %T does not wrap regfail.RegistryFailure", err)
	}
	if got := regErr.FailureClass(); got != regfail.RegistryFailureTerminal {
		t.Fatalf("FailureClass() = %q, want %q", got, regfail.RegistryFailureTerminal)
	}
	wantDetails := "provider=ghcr operation=" + discoverOperation
	if got := regErr.FailureDetails(); got != wantDetails {
		t.Fatalf("FailureDetails() = %q, want %q", got, wantDetails)
	}
	var httpErr transport.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error %T does not wrap transport.HTTPError", err)
	}
	var inner transport.HTTPError
	if errors.As(errors.Unwrap(httpErr), &inner) {
		t.Fatalf("HTTPError double-wrapped inner transport.HTTPError: %+v", inner)
	}
	if httpErr.Provider != "ghcr" || httpErr.Operation != discoverOperation || httpErr.StatusCode != 0 {
		t.Fatalf("HTTPError = {Provider:%q Operation:%q StatusCode:%d}, want {ghcr %s 0}",
			httpErr.Provider, httpErr.Operation, httpErr.StatusCode, discoverOperation)
	}
	if wantCause != nil && !errors.Is(err, wantCause) {
		t.Fatalf("errors.Is(err, %v) = false", wantCause)
	}
	assertDiscoveryFailureNoLeak(t, err, regErr, forbidden...)
}

func assertDiscoveryFailureNoLeak(t *testing.T, err error, regErr regfail.RegistryFailure, forbidden ...string) {
	t.Helper()
	assertErrorDoesNotLeak(t, err, forbidden...)
	details := regErr.FailureDetails()
	for _, needle := range forbidden {
		if needle != "" && strings.Contains(details, needle) {
			t.Fatalf("FailureDetails %q leaked forbidden substring %q", details, needle)
		}
	}
}
