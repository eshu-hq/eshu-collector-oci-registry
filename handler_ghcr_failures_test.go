// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

func TestHandleGHCRFailureClassificationsAndNoSecretLeakage(t *testing.T) {
	t.Parallel()

	const (
		org         = "example-org"
		scopeID     = "oci-registry://ghcr.io/" + org
		secretToken = "ghs_secret_failure_canary_99"
	)

	t.Run("missing or mismatched host token returns terminal auth_denied without leaking", func(t *testing.T) {
		t.Parallel()
		var logBuf bytes.Buffer
		h := Handler{Now: func() time.Time { return parityObservedAt }, Log: &logBuf}
		res, err := h.Handle(context.Background(), Request{
			ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
			Claim:           ghcrOrgClaim(org),
			Contract:        Contract(),
			Config: map[string]any{
				"targets": []any{
					map[string]any{
						"provider":  "ghcr",
						"org":       org,
						"auth_mode": runtime.AuthModeHostMinted,
					},
				},
				"host_github_app_token": map[string]any{
					"token":    secretToken,
					"scope_id": "oci-registry://ghcr.io/wrong-org",
				},
			},
		})
		if err != nil {
			t.Fatalf("Handle() error = %v", err)
		}
		if res.State != sdk.ResultTerminal || res.Statuses[0].FailureClass != regfail.RegistryFailureAuthDenied {
			t.Fatalf("result = state:%q statuses:%+v, want terminal auth_denied", res.State, res.Statuses)
		}
		if len(res.Facts) != 0 {
			t.Fatalf("failure carried %d facts, want 0", len(res.Facts))
		}
		if _, err := sdk.NewValidator(Contract()).ValidateResult(res); err != nil {
			t.Fatalf("ValidateResult() error = %v", err)
		}
		logged := decodeFailureLogLine(t, logBuf.Bytes())
		if logged.FailureClass != regfail.RegistryFailureAuthDenied || logged.Operation != hostTokenOperation || logged.HTTPStatus != 0 || logged.Detail != "" {
			t.Fatalf("log = %+v, want class=%q operation=%q status=0 detail=\"\"", logged, regfail.RegistryFailureAuthDenied, hostTokenOperation)
		}
		assertResultAndLogNoLeak(t, res, logBuf.String(), secretToken, "wrong-org")
	})

	httpCases := []struct {
		name           string
		status         int
		retryAfter     string
		wantState      sdk.ResultState
		wantClass      string
		wantDetail     string
		wantRetryAfter int
	}{
		{
			name:       "400 bad request from GitHub API is terminal with token-type detail",
			status:     http.StatusBadRequest,
			wantState:  sdk.ResultTerminal,
			wantClass:  regfail.RegistryFailureTerminal,
			wantDetail: DetailGHCROrgPackagesRejectedCheckTokenType,
		},
		{
			name:      "401 unauthorized from GitHub API is terminal auth_denied",
			status:    http.StatusUnauthorized,
			wantState: sdk.ResultTerminal,
			wantClass: regfail.RegistryFailureAuthDenied,
		},
		{
			name:       "403 missing packages:read is terminal auth_denied with packages:read detail",
			status:     http.StatusForbidden,
			wantState:  sdk.ResultTerminal,
			wantClass:  regfail.RegistryFailureAuthDenied,
			wantDetail: DetailGHCROrgPackagesForbiddenCheckPackagesRead,
		},
		{
			name:      "404 unknown org from GitHub API is terminal not_found",
			status:    http.StatusNotFound,
			wantState: sdk.ResultTerminal,
			wantClass: regfail.RegistryFailureNotFound,
		},
		{
			name:           "429 rate limited from GitHub API is retryable with Retry-After",
			status:         http.StatusTooManyRequests,
			retryAfter:     "45",
			wantState:      sdk.ResultRetryable,
			wantClass:      regfail.RegistryFailureRateLimited,
			wantRetryAfter: 45,
		},
		{
			name:           "500 internal error from GitHub API is retryable",
			status:         http.StatusInternalServerError,
			wantState:      sdk.ResultRetryable,
			wantClass:      regfail.RegistryFailureRetryable,
			wantRetryAfter: defaultRetryAfterSeconds,
		},
		{
			name:           "503 from GitHub API is retryable",
			status:         http.StatusServiceUnavailable,
			wantState:      sdk.ResultRetryable,
			wantClass:      regfail.RegistryFailureRetryable,
			wantRetryAfter: defaultRetryAfterSeconds,
		},
	}

	for _, tc := range httpCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const secretBody = "upstream-denied-body-canary"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"message":"` + secretBody + ` ` + secretToken + `"}`))
			}))
			t.Cleanup(server.Close)

			var logBuf bytes.Buffer
			h := Handler{
				Now:       func() time.Time { return parityObservedAt },
				NewClient: providerFactory{httpClient: server.Client()},
				Log:       &logBuf,
			}
			res, err := h.Handle(context.Background(), Request{
				ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
				Claim:           ghcrOrgClaim(org),
				Contract:        Contract(),
				Config: map[string]any{
					"targets": []any{
						map[string]any{
							"provider":     "ghcr",
							"org":          org,
							"auth_mode":    runtime.AuthModeHostMinted,
							"api_base_url": server.URL,
						},
					},
					"host_github_app_token": map[string]any{
						"token":    secretToken,
						"scope_id": scopeID,
					},
				},
			})
			if err != nil {
				t.Fatalf("Handle() error = %v", err)
			}
			if res.State != tc.wantState || res.Statuses[0].FailureClass != tc.wantClass {
				t.Fatalf("result = state:%q statuses:%+v, want %q / %q", res.State, res.Statuses, tc.wantState, tc.wantClass)
			}
			if len(res.Facts) != 0 {
				t.Fatalf("failure carried %d facts, want 0", len(res.Facts))
			}
			if res.Statuses[0].RetryAfterSeconds != tc.wantRetryAfter {
				t.Fatalf("RetryAfterSeconds = %d, want %d", res.Statuses[0].RetryAfterSeconds, tc.wantRetryAfter)
			}
			if _, err := sdk.NewValidator(Contract()).ValidateResult(res); err != nil {
				t.Fatalf("ValidateResult() error = %v", err)
			}
			logged := decodeFailureLogLine(t, logBuf.Bytes())
			if logged.FailureClass != tc.wantClass || logged.Operation != "list_org_packages" || logged.HTTPStatus != tc.status || logged.Detail != tc.wantDetail {
				t.Fatalf("log = %+v, want class=%q operation=list_org_packages status=%d detail=%q",
					logged, tc.wantClass, tc.status, tc.wantDetail)
			}
			assertResultAndLogNoLeak(t, res, logBuf.String(), secretToken, secretBody, server.URL, server.Listener.Addr().String())
		})
	}

	t.Run("per-repo 403 on ghcr.io/token fails terminal auth_denied with fetch_token operation", func(t *testing.T) {
		t.Parallel()
		apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`[{"name":"ok-pkg"},{"name":"denied-pkg"}]`))
		}))
		t.Cleanup(apiServer.Close)

		transport := &mockGHCRTransport{
			apiBaseURL:       apiServer.URL,
			apiClient:        apiServer.Client(),
			wantUpstreamAuth: secretToken,
			tagsByRepo:       map[string][]string{"example-org/ok-pkg": {"v1"}},
			statusByRepo:     map[string]int{"example-org/denied-pkg": http.StatusForbidden},
		}
		var logBuf bytes.Buffer
		h := Handler{
			Now:       func() time.Time { return parityObservedAt },
			NewClient: providerFactory{httpClient: &http.Client{Transport: transport}},
			Log:       &logBuf,
		}
		res, err := h.Handle(context.Background(), Request{
			ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
			Claim:           ghcrOrgClaim(org),
			Contract:        Contract(),
			Config: map[string]any{
				"targets": []any{
					map[string]any{
						"provider":     "ghcr",
						"org":          org,
						"auth_mode":    runtime.AuthModeHostMinted,
						"api_base_url": apiServer.URL,
					},
				},
				"host_github_app_token": map[string]any{
					"token":    secretToken,
					"scope_id": scopeID,
				},
			},
		})
		if err != nil {
			t.Fatalf("Handle() error = %v", err)
		}
		if res.State != sdk.ResultTerminal || res.Statuses[0].FailureClass != regfail.RegistryFailureAuthDenied {
			t.Fatalf("result = state:%q statuses:%+v, want terminal auth_denied", res.State, res.Statuses)
		}
		if len(res.Facts) != 0 {
			t.Fatalf("terminal result carried %d facts, want 0", len(res.Facts))
		}
		if _, err := sdk.NewValidator(Contract()).ValidateResult(res); err != nil {
			t.Fatalf("ValidateResult() error = %v", err)
		}
		logged := decodeFailureLogLine(t, logBuf.Bytes())
		if logged.FailureClass != regfail.RegistryFailureAuthDenied || logged.Operation != "fetch_token" || logged.HTTPStatus != http.StatusForbidden || logged.Detail != "" {
			t.Fatalf("log = %+v, want class=%q operation=fetch_token status=403 detail=\"\"", logged, regfail.RegistryFailureAuthDenied)
		}
		assertResultAndLogNoLeak(t, res, logBuf.String(), secretToken, "denied-pkg", "ok-pkg", apiServer.URL, "DENIED")
	})

	t.Run("terminal discovery redirect refusal preserves list_org_packages operation without leaking", func(t *testing.T) {
		t.Parallel()
		evilTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`[]`))
		}))
		t.Cleanup(evilTarget.Close)

		apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, evilTarget.URL+"/orgs/"+org+"/packages", http.StatusFound)
		}))
		t.Cleanup(apiServer.Close)

		var logBuf bytes.Buffer
		h := Handler{
			Now: func() time.Time { return parityObservedAt },
			Getenv: func(key string) string {
				if key == "GHCR_PAT" {
					return secretToken
				}
				return ""
			},
			NewClient: providerFactory{httpClient: apiServer.Client()},
			Log:       &logBuf,
		}
		res, err := h.Handle(context.Background(), Request{
			ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
			Claim:           ghcrOrgClaim(org),
			Contract:        Contract(),
			Config: map[string]any{
				"provider":         "ghcr",
				"org":              org,
				"bearer_token_env": "GHCR_PAT",
				"api_base_url":     apiServer.URL,
			},
		})
		if err != nil {
			t.Fatalf("Handle() error = %v", err)
		}
		if res.State != sdk.ResultTerminal || res.Statuses[0].FailureClass != regfail.RegistryFailureTerminal {
			t.Fatalf("result = state:%q statuses:%+v, want terminal %q", res.State, res.Statuses, regfail.RegistryFailureTerminal)
		}
		if len(res.Facts) != 0 {
			t.Fatalf("terminal result carried %d facts, want 0", len(res.Facts))
		}
		if _, err := sdk.NewValidator(Contract()).ValidateResult(res); err != nil {
			t.Fatalf("ValidateResult() error = %v", err)
		}
		logged := decodeFailureLogLine(t, logBuf.Bytes())
		if logged.FailureClass != regfail.RegistryFailureTerminal || logged.Operation != "list_org_packages" || logged.HTTPStatus != 0 || logged.Detail != "" {
			t.Fatalf("log = %+v, want class=%q operation=list_org_packages status=0 detail=\"\"", logged, regfail.RegistryFailureTerminal)
		}
		assertResultAndLogNoLeak(t, res, logBuf.String(), secretToken, apiServer.URL, evilTarget.URL)
	})

	t.Run("discovery transport error fails retryable with list_org_packages operation without leaking", func(t *testing.T) {
		t.Parallel()
		transport := ghcrRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, &http.MaxBytesError{Limit: 1}
		})
		var logBuf bytes.Buffer
		h := Handler{
			Now:       func() time.Time { return parityObservedAt },
			NewClient: providerFactory{httpClient: &http.Client{Transport: transport}},
			Log:       &logBuf,
		}
		res, err := h.Handle(context.Background(), Request{
			ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
			Claim:           ghcrOrgClaim(org),
			Contract:        Contract(),
			Config: map[string]any{
				"targets": []any{
					map[string]any{
						"provider":     "ghcr",
						"org":          org,
						"auth_mode":    runtime.AuthModeHostMinted,
						"api_base_url": "https://api.github.com",
					},
				},
				"host_github_app_token": map[string]any{
					"token":    secretToken,
					"scope_id": scopeID,
				},
			},
		})
		if err != nil {
			t.Fatalf("Handle() error = %v", err)
		}
		if res.State != sdk.ResultRetryable || res.Statuses[0].FailureClass != regfail.RegistryFailureRetryable {
			t.Fatalf("result = state:%q statuses:%+v, want retryable %q", res.State, res.Statuses, regfail.RegistryFailureRetryable)
		}
		if res.Statuses[0].RetryAfterSeconds != defaultRetryAfterSeconds || len(res.Facts) != 0 {
			t.Fatalf("status=%+v facts=%d, want retry_after=%d facts=0", res.Statuses[0], len(res.Facts), defaultRetryAfterSeconds)
		}
		if _, err := sdk.NewValidator(Contract()).ValidateResult(res); err != nil {
			t.Fatalf("ValidateResult() error = %v", err)
		}
		logged := decodeFailureLogLine(t, logBuf.Bytes())
		if logged.FailureClass != regfail.RegistryFailureRetryable || logged.Operation != "list_org_packages" || logged.HTTPStatus != 0 || logged.Detail != "" {
			t.Fatalf("log = %+v, want class=%q operation=list_org_packages status=0 detail=\"\"", logged, regfail.RegistryFailureRetryable)
		}
		assertResultAndLogNoLeak(t, res, logBuf.String(), secretToken, "api.github.com")
	})
}

type ghcrRoundTripFunc func(*http.Request) (*http.Response, error)

func (f ghcrRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func decodeFailureLogLine(t *testing.T, raw []byte) logLine {
	t.Helper()
	line := strings.TrimSpace(string(raw))
	if line == "" {
		t.Fatal("expected one stderr JSON diagnostic line, got empty buffer")
	}
	var decoded logLine
	if err := json.Unmarshal([]byte(line), &decoded); err != nil {
		t.Fatalf("unmarshal logLine %q: %v", line, err)
	}
	return decoded
}

func assertResultAndLogNoLeak(t *testing.T, res sdk.Result, logText string, forbidden ...string) {
	t.Helper()
	encoded, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("json.Marshal(res) error = %v", err)
	}
	resultText := string(encoded)
	for _, needle := range forbidden {
		if needle == "" {
			continue
		}
		if strings.Contains(resultText, needle) {
			t.Fatalf("sdk.Result leaked forbidden substring %q", needle)
		}
		if strings.Contains(logText, needle) {
			t.Fatalf("stderr log leaked forbidden substring %q", needle)
		}
	}
}

func TestHandleGHCRClaimDeadlineMidDiscovery(t *testing.T) {
	t.Parallel()

	const (
		org         = "example-org"
		scopeID     = "oci-registry://ghcr.io/" + org
		secretToken = "ghs_synthetic_deadline_token"
	)
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"name":"svc-1"},{"name":"svc-2"},{"name":"svc-3"},{"name":"svc-4"},{"name":"svc-5"}]`))
	}))
	t.Cleanup(apiServer.Close)

	transport := &mockGHCRTransport{
		apiBaseURL:       apiServer.URL,
		apiClient:        apiServer.Client(),
		wantUpstreamAuth: secretToken,
		onTags: func(ctx context.Context, _ string) {
			<-ctx.Done()
		},
	}

	claim := ghcrOrgClaim(org)
	claim.Deadline = parityObservedAt.Add(30 * time.Millisecond).UTC()
	h := Handler{
		Now:       func() time.Time { return parityObservedAt },
		NewClient: providerFactory{httpClient: &http.Client{Transport: transport}},
	}
	res, err := h.Handle(context.Background(), Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           claim,
		Contract:        Contract(),
		Config: map[string]any{
			"targets": []any{
				map[string]any{
					"provider":     "ghcr",
					"org":          org,
					"auth_mode":    runtime.AuthModeHostMinted,
					"api_base_url": apiServer.URL,
				},
			},
			"host_github_app_token": map[string]any{
				"token":    secretToken,
				"scope_id": scopeID,
			},
		},
	})
	if err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	if res.State != sdk.ResultRetryable || res.Statuses[0].FailureClass != FailureClaimDeadline {
		t.Fatalf("result = state:%q statuses:%+v, want retryable %q", res.State, res.Statuses, FailureClaimDeadline)
	}
	if len(res.Facts) != 0 {
		t.Fatalf("retryable deadline result carried %d facts, want 0", len(res.Facts))
	}
	if _, err := sdk.NewValidator(Contract()).ValidateResult(res); err != nil {
		t.Fatalf("ValidateResult() error = %v", err)
	}
}
