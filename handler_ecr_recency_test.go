// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

// fakeECRWithImages serves ECR GetAuthorizationToken and DescribeImages for
// private-ECR handler tests.
func fakeECRWithImages(t *testing.T, imageDetailsJSON string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		switch r.Header.Get("X-Amz-Target") {
		case "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken":
			_, _ = w.Write([]byte(ecrSuccessBody(t)))
		case "AmazonEC2ContainerRegistry_V20150921.DescribeImages":
			_, _ = w.Write([]byte(imageDetailsJSON))
		default:
			t.Errorf("unexpected X-Amz-Target %q", r.Header.Get("X-Amz-Target"))
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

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
