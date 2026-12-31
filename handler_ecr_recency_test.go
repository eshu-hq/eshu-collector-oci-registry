// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

func TestHandlePrivateECRTagLimitPrioritizesRecentlyPushedTags(t *testing.T) {
	const (
		cfgDigest   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		layerDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)
	manifestBody, _ := marshaledManifestWithMediaType(t, oci.MediaTypeOCIImageManifest, cfgDigest, layerDigest)

	distServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/v2/team/api/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"team/api","tags":["0.0.1","0.0.2","0.0.3"]}`))
		case strings.HasPrefix(r.URL.Path, "/v2/team/api/manifests/"):
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
			_, _ = w.Write([]byte(manifestBody))
		case strings.HasPrefix(r.URL.Path, "/v2/team/api/blobs/"):
			w.Header().Set("Content-Type", "application/vnd.oci.image.config.v1+json")
			_, _ = w.Write([]byte(`{"config":{}}`))
		case strings.HasPrefix(r.URL.Path, "/v2/team/api/referrers/"):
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
		case "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken":
			_, _ = w.Write([]byte(ecrSuccessBody(t)))
		case "AmazonEC2ContainerRegistry_V20150921.DescribeImages":
			_, _ = w.Write([]byte(`{"imageDetails":[` +
				`{"imageTags":["0.0.1"],"imagePushedAt":1700000001},` +
				`{"imageTags":["0.0.2"],"imagePushedAt":1700000002},` +
				`{"imageTags":["z-live-prev"],"imagePushedAt":1798000000},` +
				`{"imageTags":["z-live-curr"],"imagePushedAt":1798700000}` +
				`]}`))
		default:
			t.Errorf("unexpected X-Amz-Target %q", r.Header.Get("X-Amz-Target"))
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(ecrServer.Close)
	pinAWSEnv(t, ecrServer.URL)

	claim := handlerClaim()
	claim.Scope.ID = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api"
	claim.GenerationID = "generation-ecr-recency-1"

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
			"tag_limit":  2,
			"visibility": "private",
			"auth_mode":  "credentialed",
			"source_uri": "https://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api",
		},
	})
	if err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	if res.State != sdk.ResultPartial {
		t.Fatalf("State = %q, want %q when tag_limit truncates", res.State, sdk.ResultPartial)
	}

	var observedTags []string
	var sawTruncatedWarning bool
	for _, fact := range res.Facts {
		switch fact.Kind {
		case oci.FactKindTagObservation:
			if tag, _ := fact.Payload["tag"].(string); tag != "" {
				observedTags = append(observedTags, tag)
			}
		case oci.FactKindWarning:
			if fact.Payload["warning_code"] == oci.WarningTagListTruncated {
				sawTruncatedWarning = true
			}
		}
	}
	slices.Sort(observedTags)
	want := []string{"z-live-curr", "z-live-prev"}
	if !slices.Equal(observedTags, want) {
		t.Fatalf("observed tags = %v, want %v (most recently pushed tags must win over 0.0.1/0.0.2)", observedTags, want)
	}
	if !sawTruncatedWarning {
		t.Fatalf("expected %s warning fact when tags exceed tag_limit", oci.WarningTagListTruncated)
	}
}

func TestHandleAccountWideECRDiscoveryTagLimitPrioritizesRecentlyPushedTags(t *testing.T) {
	const (
		cfgDigest   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		layerDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)
	manifestBody, _ := marshaledManifestWithMediaType(t, oci.MediaTypeOCIImageManifest, cfgDigest, layerDigest)

	distServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/v2/team/big/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"team/big","tags":["0.0.1","0.0.2","0.0.3"]}`))
		case r.URL.Path == "/v2/team/small/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"team/small","tags":["only-tag"]}`))
		case strings.Contains(r.URL.Path, "/manifests/"):
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
			_, _ = w.Write([]byte(manifestBody))
		case strings.Contains(r.URL.Path, "/blobs/"):
			w.Header().Set("Content-Type", "application/vnd.oci.image.config.v1+json")
			_, _ = w.Write([]byte(`{"config":{}}`))
		case strings.Contains(r.URL.Path, "/referrers/"):
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
			_, _ = w.Write([]byte(`{"manifests":[]}`))
		default:
			t.Errorf("unexpected Distribution path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(distServer.Close)

	var mu sync.Mutex
	describeCalls := map[string]int{}
	ecrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		switch r.Header.Get("X-Amz-Target") {
		case "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken":
			_, _ = w.Write([]byte(ecrSuccessBody(t)))
		case "AmazonEC2ContainerRegistry_V20150921.DescribeRepositories":
			_, _ = w.Write([]byte(`{"repositories":[{"repositoryName":"team/big"},{"repositoryName":"team/small"}]}`))
		case "AmazonEC2ContainerRegistry_V20150921.DescribeImages":
			var req struct {
				RepositoryName string `json:"repositoryName"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			describeCalls[req.RepositoryName]++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"imageDetails":[` +
				`{"imageTags":["0.0.1"],"imagePushedAt":1700000001},` +
				`{"imageTags":["0.0.2"],"imagePushedAt":1700000002},` +
				`{"imageTags":["z-recent-1"],"imagePushedAt":1798000000},` +
				`{"imageTags":["z-recent-2"],"imagePushedAt":1798700000}` +
				`]}`))
		default:
			t.Errorf("unexpected X-Amz-Target %q", r.Header.Get("X-Amz-Target"))
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(ecrServer.Close)
	pinAWSEnv(t, ecrServer.URL)

	claim := handlerClaim()
	claim.Scope.ID = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com"
	claim.GenerationID = "generation-ecr-discovery-recency-1"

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
			"tag_limit":  2,
			"visibility": "private",
			"auth_mode":  "credentialed",
			"source_uri": "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
		},
	})
	if err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	if res.State != sdk.ResultPartial {
		t.Fatalf("State = %q, want %q", res.State, sdk.ResultPartial)
	}
	mu.Lock()
	bigCalls := describeCalls["team/big"]
	smallCalls := describeCalls["team/small"]
	mu.Unlock()
	if bigCalls != 1 || smallCalls != 0 {
		t.Fatalf("DescribeImages calls big=%d small=%d, want big=1 small=0", bigCalls, smallCalls)
	}

	tagsByRepo := map[string][]string{}
	for _, fact := range res.Facts {
		if fact.Kind == oci.FactKindTagObservation {
			repo, _ := fact.Payload["repository"].(string)
			tag, _ := fact.Payload["tag"].(string)
			tagsByRepo[repo] = append(tagsByRepo[repo], tag)
		}
	}
	slices.Sort(tagsByRepo["team/big"])
	if want := []string{"z-recent-1", "z-recent-2"}; !slices.Equal(tagsByRepo["team/big"], want) {
		t.Fatalf("team/big tags = %v, want %v", tagsByRepo["team/big"], want)
	}
	if want := []string{"only-tag"}; !slices.Equal(tagsByRepo["team/small"], want) {
		t.Fatalf("team/small tags = %v, want %v", tagsByRepo["team/small"], want)
	}
}

func TestHandlePrivateECRDescribeImagesAccessDeniedFallsBackWithWarning(t *testing.T) {
	const (
		cfgDigest   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		layerDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)
	manifestBody, _ := marshaledManifestWithMediaType(t, oci.MediaTypeOCIImageManifest, cfgDigest, layerDigest)

	distServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/v2/team/api/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"team/api","tags":["0.0.1","0.0.2","0.0.3"]}`))
		case strings.HasPrefix(r.URL.Path, "/v2/team/api/manifests/"):
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
			_, _ = w.Write([]byte(manifestBody))
		case strings.HasPrefix(r.URL.Path, "/v2/team/api/blobs/"):
			w.Header().Set("Content-Type", "application/vnd.oci.image.config.v1+json")
			_, _ = w.Write([]byte(`{"config":{}}`))
		case strings.HasPrefix(r.URL.Path, "/v2/team/api/referrers/"):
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
		case "AmazonEC2ContainerRegistry_V20150921.DescribeImages":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"AccessDeniedException","message":"not authorized for ecr:DescribeImages"}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(ecrServer.Close)
	pinAWSEnv(t, ecrServer.URL)

	claim := handlerClaim()
	claim.Scope.ID = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api"
	claim.GenerationID = "generation-ecr-fallback-1"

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
			"tag_limit":  2,
			"visibility": "private",
			"auth_mode":  "credentialed",
			"source_uri": "https://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api",
		},
	})
	if err != nil {
		t.Fatalf("Handle() error = %v, want graceful fallback", err)
	}
	if res.State != sdk.ResultPartial {
		t.Fatalf("State = %q, want %q", res.State, sdk.ResultPartial)
	}
	var observedTags []string
	var warningMsg string
	for _, fact := range res.Facts {
		switch fact.Kind {
		case oci.FactKindTagObservation:
			if tag, _ := fact.Payload["tag"].(string); tag != "" {
				observedTags = append(observedTags, tag)
			}
		case oci.FactKindWarning:
			if fact.Payload["warning_code"] == oci.WarningTagListTruncated {
				warningMsg, _ = fact.Payload["message"].(string)
			}
		}
	}
	slices.Sort(observedTags)
	if want := []string{"0.0.1", "0.0.2"}; !slices.Equal(observedTags, want) {
		t.Fatalf("fallback observed tags = %v, want %v", observedTags, want)
	}
	if !strings.Contains(warningMsg, "ecr:DescribeImages") {
		t.Fatalf("warning message = %q, want mention of ecr:DescribeImages", warningMsg)
	}
}
