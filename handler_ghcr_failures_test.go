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
		encoded, _ := json.Marshal(res)
		if strings.Contains(string(encoded), secretToken) || strings.Contains(logBuf.String(), secretToken) {
			t.Fatal("secret token leaked into failure result or log")
		}
	})

	httpCases := []struct {
		name           string
		status         int
		retryAfter     string
		wantState      sdk.ResultState
		wantClass      string
		wantRetryAfter int
	}{
		{
			name:      "401 unauthorized from GitHub API is terminal auth_denied",
			status:    http.StatusUnauthorized,
			wantState: sdk.ResultTerminal,
			wantClass: regfail.RegistryFailureAuthDenied,
		},
		{
			name:      "403 missing packages:read is terminal auth_denied",
			status:    http.StatusForbidden,
			wantState: sdk.ResultTerminal,
			wantClass: regfail.RegistryFailureAuthDenied,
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
			name:      "503 from GitHub API is retryable",
			status:    http.StatusServiceUnavailable,
			wantState: sdk.ResultRetryable,
			wantClass: regfail.RegistryFailureRetryable,
		},
	}

	for _, tc := range httpCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"message":"denied ` + secretToken + `"}`))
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
			if tc.wantRetryAfter > 0 && res.Statuses[0].RetryAfterSeconds != tc.wantRetryAfter {
				t.Fatalf("RetryAfterSeconds = %d, want %d", res.Statuses[0].RetryAfterSeconds, tc.wantRetryAfter)
			}
			encoded, _ := json.Marshal(res)
			if strings.Contains(string(encoded), secretToken) || strings.Contains(logBuf.String(), secretToken) {
				t.Fatal("secret token leaked into failure result or log")
			}
		})
	}

	t.Run("per-repo 403 during org discovery fails terminal auth_denied", func(t *testing.T) {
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
		h := Handler{
			Now:       func() time.Time { return parityObservedAt },
			NewClient: providerFactory{httpClient: &http.Client{Transport: transport}},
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
	})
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
