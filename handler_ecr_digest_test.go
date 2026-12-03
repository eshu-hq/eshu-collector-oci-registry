// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

type rewriteHostRoundTripper struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt rewriteHostRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = rt.target.Scheme
	cloned.URL.Host = rt.target.Host
	return rt.base.RoundTrip(cloned)
}

func routingHTTPClientForServer(t *testing.T, server *httptest.Server) *http.Client {
	t.Helper()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("url.Parse(%q) error = %v", server.URL, err)
	}
	base := server.Client()
	return &http.Client{
		Transport: rewriteHostRoundTripper{
			target: parsed,
			base:   base.Transport,
		},
		Timeout: base.Timeout,
	}
}

func marshaledManifestAndDigest(t *testing.T, configDigest, layerDigest string) (string, string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageManifest,
		"config": map[string]any{
			"mediaType": "application/vnd.oci.image.config.v1+json",
			"digest":    configDigest,
			"size":      64,
		},
		"layers": []map[string]any{
			{
				"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
				"digest":    layerDigest,
				"size":      1024,
			},
		},
	})
	if err != nil {
		t.Fatalf("json.Marshal(manifest) error = %v", err)
	}
	sum := sha256.Sum256(raw)
	return string(raw), "sha256:" + hex.EncodeToString(sum[:])
}

func TestHandleMultiRepoECRScanEmitsZeroComputedManifestDigestWarnings(t *testing.T) {
	const (
		cfgAPI1    = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		layerAPI1  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		cfgAPI2    = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		layerAPI2  = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
		cfgWorker  = "sha256:5555555555555555555555555555555555555555555555555555555555555555"
		layerWork  = "sha256:6666666666666666666666666666666666666666666666666666666666666666"
		ecrAccount = "123456789012"
	)

	apiV1Body, apiV1Digest := marshaledManifestAndDigest(t, cfgAPI1, layerAPI1)
	apiV2Body, apiV2Digest := marshaledManifestAndDigest(t, cfgAPI2, layerAPI2)
	workerBody, workerDigest := marshaledManifestAndDigest(t, cfgWorker, layerWork)

	type imageSpec struct {
		body   string
		digest string
	}
	images := map[string]map[string]imageSpec{
		"team/api": {
			"v1.0.0": {body: apiV1Body, digest: apiV1Digest},
			"v2.0.0": {body: apiV2Body, digest: apiV2Digest},
		},
		"team/worker": {
			"v1.0.0": {body: workerBody, digest: workerDigest},
			"latest": {body: workerBody, digest: workerDigest},
		},
	}

	var batchGetCalls atomic.Int32
	var distManifestCalls atomic.Int32

	distServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/v2/team/api/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"team/api","tags":["v1.0.0","v2.0.0"]}`))
		case r.URL.Path == "/v2/team/worker/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"team/worker","tags":["v1.0.0","latest"]}`))
		case strings.Contains(r.URL.Path, "/manifests/"):
			distManifestCalls.Add(1)
			t.Errorf("unexpected Distribution GetManifest HTTP call for private ECR: %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		case strings.Contains(r.URL.Path, "/blobs/"):
			w.Header().Set("Content-Type", "application/vnd.oci.image.config.v1+json")
			_, _ = w.Write([]byte(`{"config":{"Labels":{"org.opencontainers.image.source":"https://github.com/eshu-hq/example"}}}`))
		case strings.Contains(r.URL.Path, "/referrers/"):
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
			_, _ = w.Write([]byte(`{"manifests":[]}`))
		default:
			t.Errorf("unexpected Distribution path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(distServer.Close)

	ecrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		switch r.Header.Get("X-Amz-Target") {
		case "AmazonEC2ContainerRegistry_V20150921.DescribeRepositories":
			_, _ = w.Write([]byte(`{"repositories":[{"repositoryName":"team/api"},{"repositoryName":"team/worker"}]}`))
		case "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken":
			_, _ = w.Write([]byte(ecrSuccessBody(t)))
		case "AmazonEC2ContainerRegistry_V20150921.BatchGetImage":
			batchGetCalls.Add(1)
			var req struct {
				RegistryID     string `json:"registryId"`
				RepositoryName string `json:"repositoryName"`
				ImageIDs       []struct {
					ImageTag string `json:"imageTag"`
				} `json:"imageIds"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode BatchGetImage: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.RegistryID != ecrAccount {
				t.Errorf("BatchGetImage registryId = %q, want %q", req.RegistryID, ecrAccount)
			}
			tag := req.ImageIDs[0].ImageTag
			spec := images[req.RepositoryName][tag]
			resp, err := json.Marshal(map[string]any{
				"images": []map[string]any{{
					"imageId": map[string]any{
						"imageDigest": spec.digest,
						"imageTag":    tag,
					},
					"imageManifest":          spec.body,
					"imageManifestMediaType": oci.MediaTypeOCIImageManifest,
				}},
			})
			if err != nil {
				t.Errorf("marshal BatchGetImage response: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(resp)
		default:
			t.Errorf("unexpected X-Amz-Target %q", r.Header.Get("X-Amz-Target"))
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(ecrServer.Close)

	pinAWSEnv(t, ecrServer.URL)
	factory := providerFactory{httpClient: routingHTTPClientForServer(t, distServer)}
	h := Handler{
		Now:        func() time.Time { return parityObservedAt },
		NewClient:  factory,
		Discoverer: factory,
	}

	cfg := ecrDiscoveryConfig()
	delete(cfg, "assume_role")
	res, err := h.Handle(context.Background(), Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           ecrDiscoveryClaim(),
		Contract:        Contract(),
		Config:          cfg,
	})
	if err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	if res.State != sdk.ResultComplete {
		t.Fatalf("State = %q, want %q (statuses=%+v)", res.State, sdk.ResultComplete, res.Statuses)
	}
	report, err := sdk.NewValidator(Contract()).ValidateResult(res)
	if err != nil {
		t.Fatalf("ValidateResult() error = %v", err)
	}
	if report.DuplicateCount != 0 {
		t.Fatalf("DuplicateCount = %d, want 0", report.DuplicateCount)
	}
	if distManifestCalls.Load() != 0 {
		t.Fatalf("Distribution HTTP manifest calls = %d, want 0", distManifestCalls.Load())
	}
	if batchGetCalls.Load() != 4 {
		t.Fatalf("BatchGetImage calls = %d, want 4", batchGetCalls.Load())
	}

	seenTags := map[string]string{}
	seenManifests := map[string]bool{}
	for _, fact := range res.Facts {
		switch fact.Kind {
		case oci.FactKindWarning:
			t.Fatalf("unexpected warning fact in standard ECR scan: code=%v payload=%v", fact.Payload["warning_code"], fact.Payload)
		case oci.FactKindTagObservation:
			repo, _ := fact.Payload["repository"].(string)
			tag, _ := fact.Payload["tag"].(string)
			digest, _ := fact.Payload["resolved_digest"].(string)
			seenTags[repo+":"+tag] = digest
		case oci.FactKindManifest:
			repo, _ := fact.Payload["repository"].(string)
			digest, _ := fact.Payload["digest"].(string)
			seenManifests[repo+"@"+digest] = true
		}
	}

	wantTags := map[string]string{
		"team/api:v1.0.0":    apiV1Digest,
		"team/api:v2.0.0":    apiV2Digest,
		"team/worker:v1.0.0": workerDigest,
		"team/worker:latest": workerDigest,
	}
	for k, wantDigest := range wantTags {
		if got := seenTags[k]; got != wantDigest {
			t.Fatalf("tag %q digest = %q, want %q", k, got, wantDigest)
		}
	}
	for _, key := range []string{
		"team/api@" + apiV1Digest,
		"team/api@" + apiV2Digest,
		"team/worker@" + workerDigest,
	} {
		if !seenManifests[key] {
			t.Fatalf("missing manifest fact %q (seen=%v)", key, seenManifests)
		}
	}
}

func TestHandleNonECRAndBlankECRDigestStillEmitComputedManifestDigestWarning(t *testing.T) {
	const (
		cfgDigest   = "sha256:7777777777777777777777777777777777777777777777777777777777777777"
		layerDigest = "sha256:8888888888888888888888888888888888888888888888888888888888888888"
	)
	manifestBody, computedDigest := marshaledManifestAndDigest(t, cfgDigest, layerDigest)

	t.Run("non-ECR missing Docker-Content-Digest still warns", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/":
				w.WriteHeader(http.StatusOK)
			case "/v2/project/app/tags/list":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"name":"project/app","tags":["v1.0.0"]}`))
			case "/v2/project/app/manifests/v1.0.0":
				// Deliberately omit Docker-Content-Digest header.
				w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
				_, _ = w.Write([]byte(manifestBody))
			case "/v2/project/app/blobs/" + cfgDigest:
				w.Header().Set("Content-Type", "application/vnd.oci.image.config.v1+json")
				_, _ = w.Write([]byte(`{"config":{}}`))
			case "/v2/project/app/referrers/" + computedDigest:
				w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
				_, _ = w.Write([]byte(`{"manifests":[]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(server.Close)

		claim := handlerClaim()
		claim.Scope.ID = "oci-registry://harbor.example.com/project/app"
		claim.GenerationID = "generation-harbor-computed-digest"

		h := Handler{
			Now:       func() time.Time { return parityObservedAt },
			NewClient: providerFactory{httpClient: routingHTTPClientForServer(t, server)},
		}
		res, err := h.Handle(context.Background(), Request{
			ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
			Claim:           claim,
			Contract:        Contract(),
			Config: map[string]any{
				"provider":   "harbor",
				"base_url":   "https://harbor.example.com",
				"repository": "project/app",
				"tag_limit":  10,
				"visibility": "public",
				"auth_mode":  "anonymous",
				"source_uri": "https://harbor.example.com/project/app",
			},
		})
		if err != nil {
			t.Fatalf("Handle() error = %v", err)
		}
		if res.State != sdk.ResultComplete {
			t.Fatalf("State = %q, want complete", res.State)
		}
		var foundComputedWarning bool
		for _, fact := range res.Facts {
			if fact.Kind == oci.FactKindWarning && fact.Payload["warning_code"] == oci.WarningComputedManifestDigest {
				foundComputedWarning = true
			}
		}
		if !foundComputedWarning {
			t.Fatal("non-ECR fetch omitting Docker-Content-Digest did not emit computed_manifest_digest warning")
		}
	})

	t.Run("ECR BatchGetImage with blank imageDigest still warns", func(t *testing.T) {
		distServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/":
				w.WriteHeader(http.StatusOK)
			case "/v2/team/api/tags/list":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"name":"team/api","tags":["v1.0.0"]}`))
			case "/v2/team/api/blobs/" + cfgDigest:
				w.Header().Set("Content-Type", "application/vnd.oci.image.config.v1+json")
				_, _ = w.Write([]byte(`{"config":{}}`))
			case "/v2/team/api/referrers/" + computedDigest:
				w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
				_, _ = w.Write([]byte(`{"manifests":[]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(distServer.Close)

		ecrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			switch r.Header.Get("X-Amz-Target") {
			case "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken":
				_, _ = w.Write([]byte(ecrSuccessBody(t)))
			case "AmazonEC2ContainerRegistry_V20150921.BatchGetImage":
				resp, _ := json.Marshal(map[string]any{
					"images": []map[string]any{{
						"imageId":                map[string]any{"imageTag": "v1.0.0"},
						"imageManifest":          manifestBody,
						"imageManifestMediaType": oci.MediaTypeOCIImageManifest,
					}},
				})
				_, _ = w.Write(resp)
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		t.Cleanup(ecrServer.Close)
		pinAWSEnv(t, ecrServer.URL)

		claim := handlerClaim()
		claim.Scope.ID = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api"
		claim.GenerationID = "generation-ecr-blank-digest"

		h := Handler{
			Now:       func() time.Time { return parityObservedAt },
			NewClient: providerFactory{httpClient: routingHTTPClientForServer(t, distServer)},
		}
		res, err := h.Handle(context.Background(), Request{
			ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
			Claim:           claim,
			Contract:        Contract(),
			Config: map[string]any{
				"provider":   "ecr",
				"registry":   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				"region":     "us-east-1",
				"repository": "team/api",
				"tag_limit":  10,
				"visibility": "private",
				"auth_mode":  "credentialed",
				"source_uri": "https://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api",
			},
		})
		if err != nil {
			t.Fatalf("Handle() error = %v", err)
		}
		var foundComputedWarning bool
		for _, fact := range res.Facts {
			if fact.Kind == oci.FactKindWarning && fact.Payload["warning_code"] == oci.WarningComputedManifestDigest {
				foundComputedWarning = true
			}
		}
		if !foundComputedWarning {
			t.Fatal("ECR BatchGetImage with blank imageDigest did not emit computed_manifest_digest warning")
		}
	})
}
