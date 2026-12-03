// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

func ghcrOrgClaim(org string) sdk.Claim {
	claim := handlerClaim()
	claim.Scope.ID = "oci-registry://ghcr.io/" + org
	claim.GenerationID = "generation-ghcr-org-1"
	return claim
}

// mockGHCRTransport routes GitHub Packages API requests to apiServer and
// serves GHCR /token + /v2/* Distribution endpoints in-memory so Handler runs
// the full production providerFactory + oci/ghcr + oci/distribution stack with
// zero network access and full -race coverage.
type mockGHCRTransport struct {
	apiBaseURL       string
	apiClient        *http.Client
	wantUpstreamAuth string
	tagsByRepo       map[string][]string
	statusByRepo     map[string]int
	onTags           func(ctx context.Context, repo string)

	mu            sync.Mutex
	tokenScopes   []string
	tokenRequests atomic.Int32
}

func (m *mockGHCRTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if m.apiBaseURL != "" && strings.HasPrefix(req.URL.String(), m.apiBaseURL) {
		return m.apiClient.Transport.RoundTrip(req)
	}
	if req.URL.Host != "ghcr.io" {
		return nil, fmt.Errorf("unexpected outbound host %q", req.URL.Host)
	}
	if req.URL.Path == "/token" {
		m.tokenRequests.Add(1)
		user, pass, ok := req.BasicAuth()
		if !ok || user != "x-access-token" || pass != m.wantUpstreamAuth {
			return jsonResponse(req, http.StatusUnauthorized, `{"errors":[{"code":"UNAUTHORIZED"}]}`, nil), nil
		}
		scope := req.URL.Query().Get("scope")
		m.mu.Lock()
		m.tokenScopes = append(m.tokenScopes, scope)
		m.mu.Unlock()
		repo := strings.TrimSuffix(strings.TrimPrefix(scope, "repository:"), ":pull")
		if status := m.statusByRepo[repo]; status != 0 {
			return jsonResponse(req, status, `{"errors":[{"code":"DENIED"}]}`, nil), nil
		}
		return jsonResponse(req, http.StatusOK, fmt.Sprintf(`{"token":"pull-for-%s"}`, repo), nil), nil
	}
	if req.URL.Path == "/v2/" {
		return jsonResponse(req, http.StatusOK, `{}`, http.Header{"Docker-Distribution-Api-Version": []string{"registry/2.0"}}), nil
	}
	trimmed := strings.TrimPrefix(req.URL.Path, "/v2/")
	if repo, ok := strings.CutSuffix(trimmed, "/tags/list"); ok {
		if m.onTags != nil {
			m.onTags(req.Context(), repo)
		}
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		if got, want := req.Header.Get("Authorization"), "Bearer pull-for-"+repo; got != want {
			return jsonResponse(req, http.StatusUnauthorized, `{"message":"wrong pull token"}`, nil), nil
		}
		tags := m.tagsByRepo[repo]
		encoded, _ := json.Marshal(map[string]any{"name": repo, "tags": tags})
		return jsonResponse(req, http.StatusOK, string(encoded), nil), nil
	}
	if idx := strings.Index(trimmed, "/manifests/"); idx > 0 {
		repo := trimmed[:idx]
		if got, want := req.Header.Get("Authorization"), "Bearer pull-for-"+repo; got != want {
			return jsonResponse(req, http.StatusUnauthorized, `{"message":"wrong pull token"}`, nil), nil
		}
		manifest := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":12},"layers":[]}`
		return jsonResponse(req, http.StatusOK, manifest, http.Header{
			"Content-Type":          []string{oci.MediaTypeOCIImageManifest},
			"Docker-Content-Digest": []string{"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		}), nil
	}
	if strings.Contains(trimmed, "/blobs/") {
		return jsonResponse(req, http.StatusOK, `{"config":{"Labels":{}}}`, nil), nil
	}
	if strings.Contains(trimmed, "/referrers/") {
		return jsonResponse(req, http.StatusOK, `{"manifests":[]}`, nil), nil
	}
	return jsonResponse(req, http.StatusNotFound, `{"message":"not found"}`, nil), nil
}

func jsonResponse(req *http.Request, status int, body string, extra http.Header) *http.Response {
	h := http.Header{"Content-Type": []string{"application/json"}}
	for k, vals := range extra {
		h[k] = append([]string(nil), vals...)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func TestHandleGHCROrgDiscoveryEndToEndHostMintedAndTruncated(t *testing.T) {
	t.Parallel()

	const (
		org         = "example-org"
		scopeID     = "oci-registry://ghcr.io/" + org
		secretToken = "ghs_synthetic_end_to_end_host_token"
	)

	run := func(repoLimit int) (sdk.Result, *mockGHCRTransport) {
		t.Helper()
		var apiServer *httptest.Server
		apiServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Authorization"); got != "Bearer "+secretToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.URL.Query().Get("page") == "" {
				w.Header().Set("Link", fmt.Sprintf(`<%s/orgs/example-org/packages?package_type=container&per_page=100&page=2>; rel="next"`, apiServer.URL))
				_, _ = w.Write([]byte(`[{"name":"zeta"},{"name":"alpha"}]`))
				return
			}
			_, _ = w.Write([]byte(`[{"name":"beta"},{"name":"nested%2Fworker"}]`))
		}))
		t.Cleanup(apiServer.Close)

		transport := &mockGHCRTransport{
			apiBaseURL:       apiServer.URL,
			apiClient:        apiServer.Client(),
			wantUpstreamAuth: secretToken,
			tagsByRepo: map[string][]string{
				"example-org/alpha":         {"v1"},
				"example-org/beta":          {"v2"},
				"example-org/nested/worker": {"v3"},
				"example-org/zeta":          {},
			},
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
						"provider":         "ghcr",
						"org":              org,
						"auth_mode":        runtime.AuthModeHostMinted,
						"repository_limit": repoLimit,
						"api_base_url":     apiServer.URL,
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
		if _, err := sdk.NewValidator(Contract()).ValidateResult(res); err != nil {
			t.Fatalf("ValidateResult() error = %v", err)
		}
		encoded, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("json.Marshal(res) error = %v", err)
		}
		if strings.Contains(string(encoded), secretToken) || strings.Contains(logBuf.String(), secretToken) {
			t.Fatal("host_github_app_token leaked into result or log output")
		}
		return res, transport
	}

	complete, transport := run(10)
	if complete.State != sdk.ResultComplete {
		t.Fatalf("complete State = %q, want complete (statuses=%+v)", complete.State, complete.Statuses)
	}
	if transport.tokenRequests.Load() != 4 {
		t.Fatalf("GHCR /token requests = %d, want 4 (one per discovered repo)", transport.tokenRequests.Load())
	}
	var repoIDs []string
	for _, fact := range complete.Facts {
		if fact.SourceRef.ScopeID != scopeID {
			t.Fatalf("fact %q SourceRef.ScopeID = %q, want %q", fact.Kind, fact.SourceRef.ScopeID, scopeID)
		}
		if fact.Kind == oci.FactKindRepository {
			repoIDs = append(repoIDs, fact.Payload["repository_id"].(string))
			if got := fact.Payload["auth_mode"]; got != string(oci.AuthModeCredentialed) {
				t.Fatalf("repository fact auth_mode = %#v, want credentialed", got)
			}
		}
	}
	wantRepoIDs := []string{
		"oci-registry://ghcr.io/example-org/alpha",
		"oci-registry://ghcr.io/example-org/beta",
		"oci-registry://ghcr.io/example-org/nested/worker",
		"oci-registry://ghcr.io/example-org/zeta",
	}
	if !slices.Equal(repoIDs, wantRepoIDs) {
		t.Fatalf("repository facts order = %v, want %v", repoIDs, wantRepoIDs)
	}

	partial, _ := run(2)
	if partial.State != sdk.ResultPartial {
		t.Fatalf("truncated State = %q, want partial", partial.State)
	}
	var sawTruncWarning bool
	for _, fact := range partial.Facts {
		if fact.Kind == oci.FactKindWarning && fact.Payload["warning_code"] == oci.WarningRepositoryListTruncated {
			sawTruncWarning = true
		}
	}
	if !sawTruncWarning {
		t.Fatal("truncated result missing repository_list_truncated warning fact")
	}
}

func TestHandleGHCROrgDiscoveryBearerTokenEnvAndEmptyOrg(t *testing.T) {
	t.Parallel()

	const (
		org       = "example-org"
		envSecret = "ghp_synthetic_bearer_env_secret_77"
	)
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+envSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(apiServer.Close)

	var logBuf bytes.Buffer
	h := Handler{
		Now: func() time.Time { return parityObservedAt },
		Getenv: func(key string) string {
			if key == "GHCR_TOKEN" {
				return envSecret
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
			"bearer_token_env": "GHCR_TOKEN",
			"api_base_url":     apiServer.URL,
		},
	})
	if err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	if res.State != sdk.ResultComplete || len(res.Facts) != 0 {
		t.Fatalf("empty org result = state:%q facts:%d, want complete with 0 facts", res.State, len(res.Facts))
	}
	if _, err := sdk.NewValidator(Contract()).ValidateResult(res); err != nil {
		t.Fatalf("ValidateResult() error = %v", err)
	}
	encoded, _ := json.Marshal(res)
	if strings.Contains(string(encoded), envSecret) || strings.Contains(logBuf.String(), envSecret) {
		t.Fatal("bearer_token_env value leaked into result or log output")
	}
}
