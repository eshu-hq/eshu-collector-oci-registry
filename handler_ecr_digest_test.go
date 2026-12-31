// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/ecr"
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

func TestHandleMultiRepoECRScanEmitsZeroComputedManifestDigestWarnings(t *testing.T) {
	const (
		cfgAPI1     = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		layerAPI1   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		cfgAPI2     = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		layerAPI2   = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
		cfgWorker   = "sha256:5555555555555555555555555555555555555555555555555555555555555555"
		layerWorker = "sha256:6666666666666666666666666666666666666666666666666666666666666666"
	)

	// The api indexes share two real, content-addressed platform children,
	// which the runtime fetches by digest once per scan.
	amd64Body, amd64Digest := marshaledManifestWithMediaType(t, oci.MediaTypeOCIImageManifest, cfgWorker, layerAPI1)
	arm64Body, arm64Digest := marshaledManifestWithMediaType(t, oci.MediaTypeOCIImageManifest, cfgAPI1, layerWorker)

	apiOCIBody, apiOCIDigest := marshaledManifestWithMediaType(t, oci.MediaTypeOCIImageManifest, cfgAPI1, layerAPI1)
	apiDockerBody, apiDockerDigest := marshaledManifestWithMediaType(t, oci.MediaTypeDockerImageManifest, cfgAPI2, layerAPI2)
	apiIndexBody, apiIndexDigest := marshaledIndexWithMediaType(t, oci.MediaTypeOCIImageIndex, oci.MediaTypeOCIImageManifest, amd64Digest, arm64Digest)
	apiGenericCTIndexBody, apiGenericCTIndexDigest := marshaledIndexWithMediaType(t, oci.MediaTypeOCIImageIndex, oci.MediaTypeOCIImageManifest, arm64Digest, amd64Digest)
	apiListBody, apiListDigest := marshaledIndexWithMediaType(t, oci.MediaTypeDockerManifestList, oci.MediaTypeDockerImageManifest, amd64Digest, arm64Digest)
	workerBody, workerDigest := marshaledManifestWithMediaType(t, oci.MediaTypeOCIImageManifest, cfgWorker, layerWorker)

	type imageSpec struct {
		body      string
		mediaType string
	}
	manifests := map[string]imageSpec{
		"/v2/team/api/manifests/v1-oci":                  {body: apiOCIBody, mediaType: oci.MediaTypeOCIImageManifest},
		"/v2/team/api/manifests/v2-docker":               {body: apiDockerBody, mediaType: oci.MediaTypeDockerImageManifest},
		"/v2/team/api/manifests/v3-oci-index":            {body: apiIndexBody, mediaType: oci.MediaTypeOCIImageIndex},
		"/v2/team/api/manifests/v4-docker-list":          {body: apiListBody, mediaType: oci.MediaTypeDockerManifestList},
		"/v2/team/api/manifests/v5-oci-index-generic-ct": {body: apiGenericCTIndexBody, mediaType: "application/json"},
		"/v2/team/worker/manifests/v1.0.0":               {body: workerBody, mediaType: oci.MediaTypeOCIImageManifest},
		"/v2/team/worker/manifests/latest":               {body: workerBody, mediaType: oci.MediaTypeOCIImageManifest},
		"/v2/team/api/manifests/" + amd64Digest:          {body: amd64Body, mediaType: oci.MediaTypeOCIImageManifest},
		"/v2/team/api/manifests/" + arm64Digest:          {body: arm64Body, mediaType: oci.MediaTypeOCIImageManifest},
	}

	var distManifestCalls atomic.Int32
	distServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/v2/team/api/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"team/api","tags":["v1-oci","v2-docker","v3-oci-index","v4-docker-list","v5-oci-index-generic-ct"]}`))
		case r.URL.Path == "/v2/team/worker/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"team/worker","tags":["v1.0.0","latest"]}`))
		case strings.Contains(r.URL.Path, "/manifests/"):
			distManifestCalls.Add(1)
			spec, ok := manifests[r.URL.Path]
			if !ok {
				t.Errorf("unexpected Distribution manifest path %q", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			// Deliberately omit Docker-Content-Digest to mirror private ECR.
			w.Header().Set("Content-Type", spec.mediaType)
			_, _ = w.Write([]byte(spec.body))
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
		case "AmazonEC2ContainerRegistry_V20150921.DescribeImages":
			var req struct {
				RepositoryName string `json:"repositoryName"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.RepositoryName {
			case "team/api":
				_, _ = w.Write([]byte(`{"imageDetails":[{"imageTags":["v1-oci"],"imagePushedAt":1700000001},{"imageTags":["v2-docker"],"imagePushedAt":1700000002},{"imageTags":["v3-oci-index"],"imagePushedAt":1700000003},{"imageTags":["v4-docker-list"],"imagePushedAt":1700000004},{"imageTags":["v5-oci-index-generic-ct"],"imagePushedAt":1700000005}]}`))
			case "team/worker":
				_, _ = w.Write([]byte(`{"imageDetails":[{"imageTags":["v1.0.0"],"imagePushedAt":1700000001},{"imageTags":["latest"],"imagePushedAt":1700000002}]}`))
			default:
				t.Errorf("unexpected DescribeImages repository %q", req.RepositoryName)
				w.WriteHeader(http.StatusNotFound)
			}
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
	// Seven tags plus the two shared platform children, each fetched once.
	if distManifestCalls.Load() != 9 {
		t.Fatalf("Distribution manifest calls = %d, want 9", distManifestCalls.Load())
	}

	seenTags := map[string]string{}
	seenManifests := map[string]bool{}
	seenIndexes := map[string]string{}
	for _, fact := range res.Facts {
		switch fact.Kind {
		case oci.FactKindWarning:
			t.Fatalf("unexpected warning fact in private ECR scan: code=%v payload=%v", fact.Payload["warning_code"], fact.Payload)
		case oci.FactKindTagObservation:
			repo, _ := fact.Payload["repository"].(string)
			tag, _ := fact.Payload["tag"].(string)
			digest, _ := fact.Payload["resolved_digest"].(string)
			seenTags[repo+":"+tag] = digest
		case oci.FactKindManifest:
			repo, _ := fact.Payload["repository"].(string)
			digest, _ := fact.Payload["digest"].(string)
			seenManifests[repo+"@"+digest] = true
		case oci.FactKindIndex:
			repo, _ := fact.Payload["repository"].(string)
			digest, _ := fact.Payload["digest"].(string)
			mt, _ := fact.Payload["media_type"].(string)
			seenIndexes[repo+"@"+digest] = mt
		}
	}

	wantTags := map[string]string{
		"team/api:v1-oci":                  apiOCIDigest,
		"team/api:v2-docker":               apiDockerDigest,
		"team/api:v3-oci-index":            apiIndexDigest,
		"team/api:v4-docker-list":          apiListDigest,
		"team/api:v5-oci-index-generic-ct": apiGenericCTIndexDigest,
		"team/worker:v1.0.0":               workerDigest,
		"team/worker:latest":               workerDigest,
	}
	for k, wantDigest := range wantTags {
		if got := seenTags[k]; got != wantDigest {
			t.Fatalf("tag %q digest = %q, want %q", k, got, wantDigest)
		}
	}
	for _, key := range []string{
		"team/api@" + apiOCIDigest,
		"team/api@" + apiDockerDigest,
		"team/worker@" + workerDigest,
	} {
		if !seenManifests[key] {
			t.Fatalf("missing manifest fact %q (seen=%v)", key, seenManifests)
		}
	}
	if seenManifests["team/api@"+apiGenericCTIndexDigest] {
		t.Fatalf("generic Content-Type OCI index %q was misclassified as image_manifest", apiGenericCTIndexDigest)
	}
	for key, wantMT := range map[string]string{
		"team/api@" + apiIndexDigest:          oci.MediaTypeOCIImageIndex,
		"team/api@" + apiGenericCTIndexDigest: oci.MediaTypeOCIImageIndex,
		"team/api@" + apiListDigest:           oci.MediaTypeDockerManifestList,
	} {
		if got := seenIndexes[key]; got != wantMT {
			t.Fatalf("index fact %q media_type = %q, want %q (seen=%v)", key, got, wantMT, seenIndexes)
		}
	}
}

func TestHandleComputedManifestDigestWarningsPreservedWhereRequired(t *testing.T) {
	const (
		cfgDigest   = "sha256:9999999999999999999999999999999999999999999999999999999999999999"
		layerDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)
	manifestBody, _ := marshaledManifestWithMediaType(t, oci.MediaTypeOCIImageManifest, cfgDigest, layerDigest)
	schema1Body := `{"schemaVersion":1,"name":"team/legacy","tag":"v1.0.0","fsLayers":[],"signatures":[]}`

	cases := []struct {
		name        string
		scopeID     string
		repo        string
		contentType string
		body        string
		needsECR    bool
		config      map[string]any
	}{
		{
			name:        "non-ECR harbor omitting Docker-Content-Digest warns",
			scopeID:     "oci-registry://harbor.example.com/project/app",
			repo:        "project/app",
			contentType: oci.MediaTypeOCIImageManifest,
			body:        manifestBody,
			config: map[string]any{
				"provider":   "harbor",
				"base_url":   "https://harbor.example.com",
				"repository": "project/app",
				"tag_limit":  10,
				"visibility": "public",
				"auth_mode":  "anonymous",
				"source_uri": "https://harbor.example.com/project/app",
			},
		},
		{
			name:        "public.ecr.aws omitting Docker-Content-Digest warns",
			scopeID:     "oci-registry://" + ecr.PublicRegistryHost + "/bitnami/nginx",
			repo:        "bitnami/nginx",
			contentType: oci.MediaTypeOCIImageManifest,
			body:        manifestBody,
			needsECR:    true,
			config: map[string]any{
				"provider":   "ecr",
				"registry":   ecr.PublicRegistryHost,
				"region":     "us-east-1",
				"repository": "bitnami/nginx",
				"tag_limit":  10,
				"visibility": "public",
				"auth_mode":  "credentialed",
				"source_uri": "https://" + ecr.PublicRegistryHost + "/bitnami/nginx",
			},
		},
		{
			name:        "custom proxy ECR host omitting Docker-Content-Digest warns",
			scopeID:     "oci-registry://ecr-proxy.example.com/team/api",
			repo:        "team/api",
			contentType: oci.MediaTypeOCIImageManifest,
			body:        manifestBody,
			needsECR:    true,
			config: map[string]any{
				"provider":   "ecr",
				"registry":   "ecr-proxy.example.com",
				"region":     "us-east-1",
				"repository": "team/api",
				"tag_limit":  10,
				"visibility": "private",
				"auth_mode":  "credentialed",
				"source_uri": "https://ecr-proxy.example.com/team/api",
			},
		},
		{
			name:        "private ECR docker schema 1 omitting Docker-Content-Digest warns",
			scopeID:     "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/legacy",
			repo:        "team/legacy",
			contentType: "application/vnd.docker.distribution.manifest.v1+prettyjws",
			body:        schema1Body,
			needsECR:    true,
			config: map[string]any{
				"provider":   "ecr",
				"registry":   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				"region":     "us-east-1",
				"repository": "team/legacy",
				"tag_limit":  10,
				"visibility": "private",
				"auth_mode":  "credentialed",
				"source_uri": "https://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/legacy",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			distServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v2/":
					w.WriteHeader(http.StatusOK)
				case r.URL.Path == "/v2/"+tc.repo+"/tags/list":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"name":"` + tc.repo + `","tags":["v1.0.0"]}`))
				case r.URL.Path == "/v2/"+tc.repo+"/manifests/v1.0.0":
					// Deliberately omit Docker-Content-Digest header.
					w.Header().Set("Content-Type", tc.contentType)
					_, _ = w.Write([]byte(tc.body))
				case strings.HasPrefix(r.URL.Path, "/v2/"+tc.repo+"/blobs/"):
					w.Header().Set("Content-Type", "application/vnd.oci.image.config.v1+json")
					_, _ = w.Write([]byte(`{"config":{}}`))
				case strings.HasPrefix(r.URL.Path, "/v2/"+tc.repo+"/referrers/"):
					w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
					_, _ = w.Write([]byte(`{"manifests":[]}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(distServer.Close)

			if tc.needsECR {
				ecrServer := fakeECRWithImages(t, `{"imageDetails":[{"imageTags":["v1.0.0"],"imagePushedAt":1700000001}]}`)
				pinAWSEnv(t, ecrServer.URL)
			}

			claim := handlerClaim()
			claim.Scope.ID = tc.scopeID
			claim.GenerationID = "generation-computed-warning"

			h := Handler{
				Now:       func() time.Time { return parityObservedAt },
				NewClient: providerFactory{httpClient: routingHTTPClientForServer(t, distServer)},
			}
			res, err := h.Handle(context.Background(), Request{
				ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
				Claim:           claim,
				Contract:        Contract(),
				Config:          tc.config,
			})
			if err != nil {
				t.Fatalf("Handle() error = %v", err)
			}
			if res.State != sdk.ResultComplete {
				t.Fatalf("State = %q, want complete (statuses=%+v)", res.State, res.Statuses)
			}
			var foundComputedWarning bool
			for _, fact := range res.Facts {
				if fact.Kind == oci.FactKindWarning && fact.Payload["warning_code"] == oci.WarningComputedManifestDigest {
					foundComputedWarning = true
				}
			}
			if !foundComputedWarning {
				t.Fatalf("%s: expected %s warning fact, got none", tc.name, oci.WarningComputedManifestDigest)
			}
		})
	}
}

func TestHandlePrivateECRDigestMismatchFailsClosed(t *testing.T) {
	const (
		cfgDigest   = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		layerDigest = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		wrongDigest = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	)
	manifestBody, _ := marshaledManifestWithMediaType(t, oci.MediaTypeOCIImageManifest, cfgDigest, layerDigest)

	cases := []struct {
		name         string
		references   []string
		headerDigest string
	}{
		{
			name:         "conflicting Docker-Content-Digest header fails closed",
			headerDigest: wrongDigest,
		},
		{
			name:       "digest-addressed reference body mismatch fails closed",
			references: []string{wrongDigest},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			distServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v2/":
					w.WriteHeader(http.StatusOK)
				case r.URL.Path == "/v2/team/api/tags/list":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"name":"team/api","tags":["v1.0.0"]}`))
				case strings.HasPrefix(r.URL.Path, "/v2/team/api/manifests/"):
					w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
					if tc.headerDigest != "" {
						w.Header().Set("Docker-Content-Digest", tc.headerDigest)
					}
					_, _ = w.Write([]byte(manifestBody))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(distServer.Close)

			ecrServer := fakeECRWithImages(t, `{"imageDetails":[{"imageTags":["v1.0.0"],"imagePushedAt":1700000001}]}`)
			pinAWSEnv(t, ecrServer.URL)

			cfg := map[string]any{
				"provider":   "ecr",
				"registry":   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				"region":     "us-east-1",
				"repository": "team/api",
				"tag_limit":  10,
				"visibility": "private",
				"auth_mode":  "credentialed",
				"source_uri": "https://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api",
			}
			if len(tc.references) > 0 {
				cfg["references"] = tc.references
			}

			claim := handlerClaim()
			claim.Scope.ID = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api"
			claim.GenerationID = "generation-ecr-digest-mismatch"

			h := Handler{
				Now:       func() time.Time { return parityObservedAt },
				NewClient: providerFactory{httpClient: routingHTTPClientForServer(t, distServer)},
			}
			res, err := h.Handle(context.Background(), Request{
				ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
				Claim:           claim,
				Contract:        Contract(),
				Config:          cfg,
			})
			if err != nil {
				t.Fatalf("Handle() error = %v", err)
			}
			if res.State != sdk.ResultTerminal {
				t.Fatalf("State = %q, want %q", res.State, sdk.ResultTerminal)
			}
			if len(res.Facts) != 0 {
				t.Fatalf("Facts len = %d, want 0", len(res.Facts))
			}
			if len(res.Statuses) != 1 || res.Statuses[0].FailureClass != regfail.RegistryFailureTerminal {
				t.Fatalf("Statuses = %+v, want single %q failure", res.Statuses, regfail.RegistryFailureTerminal)
			}
		})
	}
}
