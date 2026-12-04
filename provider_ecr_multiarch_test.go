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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/ecr"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
)

func marshaledIndexAndDigest(t *testing.T, amd64Digest, arm64Digest string) (string, string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageIndex,
		"manifests": []map[string]any{
			{
				"mediaType": oci.MediaTypeOCIImageManifest,
				"digest":    amd64Digest,
				"size":      512,
				"platform": map[string]any{
					"os":           "linux",
					"architecture": "amd64",
				},
			},
			{
				"mediaType": oci.MediaTypeOCIImageManifest,
				"digest":    arm64Digest,
				"size":      512,
				"platform": map[string]any{
					"os":           "linux",
					"architecture": "arm64",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("json.Marshal(index) error = %v", err)
	}
	sum := sha256.Sum256(raw)
	return string(raw), "sha256:" + hex.EncodeToString(sum[:])
}

func TestProviderFactoryAndRuntimeSourceECRSingleAndMultiArch(t *testing.T) {
	const (
		accountID   = "123456789012"
		cfgDigest   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		layerDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		amd64Digest = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		arm64Digest = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	)

	singleBody, singleDigest := marshaledManifestAndDigest(t, cfgDigest, layerDigest)
	indexBody, indexDigest := marshaledIndexAndDigest(t, amd64Digest, arm64Digest)

	wantAccepted := []string{
		oci.MediaTypeOCIImageManifest,
		oci.MediaTypeOCIImageIndex,
		oci.MediaTypeDockerImageManifest,
		oci.MediaTypeDockerManifestList,
	}

	var batchGetCalls atomic.Int32
	var distManifestCalls atomic.Int32
	var allowDistManifest atomic.Bool

	distServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			w.WriteHeader(http.StatusOK)
		case "/v2/team/api/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"team/api","tags":["v1-single","v2-multi"]}`))
		case "/v2/team/api/manifests/v1-single":
			distManifestCalls.Add(1)
			if !allowDistManifest.Load() {
				t.Errorf("unexpected Distribution GetManifest call for private ECR: %s", r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
			w.Header().Set("Docker-Content-Digest", singleDigest)
			_, _ = w.Write([]byte(singleBody))
		case "/v2/team/api/blobs/" + cfgDigest:
			w.Header().Set("Content-Type", "application/vnd.oci.image.config.v1+json")
			_, _ = w.Write([]byte(`{"config":{}}`))
		case "/v2/team/api/referrers/" + singleDigest, "/v2/team/api/referrers/" + indexDigest:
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
		case "AmazonEC2ContainerRegistry_V20150921.BatchGetImage":
			batchGetCalls.Add(1)
			var req struct {
				RegistryID         string   `json:"registryId"`
				RepositoryName     string   `json:"repositoryName"`
				AcceptedMediaTypes []string `json:"acceptedMediaTypes"`
				ImageIDs           []struct {
					ImageTag string `json:"imageTag"`
				} `json:"imageIds"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode BatchGetImage: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.RegistryID != accountID {
				t.Errorf("BatchGetImage registryId = %q, want %q", req.RegistryID, accountID)
			}
			if !slices.Equal(req.AcceptedMediaTypes, wantAccepted) {
				t.Errorf("BatchGetImage acceptedMediaTypes = %v, want %v", req.AcceptedMediaTypes, wantAccepted)
			}
			tag := req.ImageIDs[0].ImageTag
			var body, digest, mediaType string
			switch tag {
			case "v1-single":
				body, digest, mediaType = singleBody, singleDigest, oci.MediaTypeOCIImageManifest
			case "v2-multi":
				body, digest, mediaType = indexBody, indexDigest, oci.MediaTypeOCIImageIndex
			default:
				t.Errorf("unexpected BatchGetImage tag %q", tag)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			resp, err := json.Marshal(map[string]any{
				"images": []map[string]any{{
					"imageId": map[string]any{
						"imageDigest": digest,
						"imageTag":    tag,
					},
					"imageManifest":          body,
					"imageManifestMediaType": mediaType,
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
	source := &runtime.Source{
		Config: runtime.Config{
			CollectorInstanceID: "collector-ecr-multiarch-test",
			Targets: []runtime.TargetConfig{{
				Provider:   oci.ProviderECR,
				Registry:   accountID + ".dkr.ecr.us-east-1.amazonaws.com",
				Region:     "us-east-1",
				Repository: "team/api",
				TagLimit:   10,
				Visibility: oci.VisibilityPrivate,
				AuthMode:   oci.AuthModeCredentialed,
				SourceURI:  "https://" + accountID + ".dkr.ecr.us-east-1.amazonaws.com/team/api",
			}},
		},
		ClientFactory: factory,
		Clock:         func() time.Time { return parityObservedAt },
	}

	collected, ok, err := source.Next(context.Background())
	if err != nil {
		t.Fatalf("Source.Next() error = %v", err)
	}
	if !ok {
		t.Fatal("Source.Next() ok = false, want true")
	}
	if distManifestCalls.Load() != 0 {
		t.Fatalf("Distribution manifest calls for private ECR = %d, want 0", distManifestCalls.Load())
	}
	if batchGetCalls.Load() != 2 {
		t.Fatalf("BatchGetImage calls = %d, want 2", batchGetCalls.Load())
	}

	var gotManifestDigest, gotIndexDigest string
	seenTags := map[string]string{}
	for _, fact := range collected.Facts {
		switch fact.Kind {
		case oci.FactKindWarning:
			if code, _ := fact.Payload["warning_code"].(string); code == oci.WarningComputedManifestDigest {
				t.Fatalf("unexpected %s warning fact: %+v", oci.WarningComputedManifestDigest, fact.Payload)
			}
			t.Fatalf("unexpected warning fact: %+v", fact.Payload)
		case oci.FactKindManifest:
			gotManifestDigest, _ = fact.Payload["digest"].(string)
		case oci.FactKindIndex:
			gotIndexDigest, _ = fact.Payload["digest"].(string)
		case oci.FactKindTagObservation:
			tag, _ := fact.Payload["tag"].(string)
			digest, _ := fact.Payload["resolved_digest"].(string)
			seenTags[tag] = digest
		}
	}

	if gotManifestDigest != singleDigest {
		t.Fatalf("emitted %s digest = %q, want %q", oci.FactKindManifest, gotManifestDigest, singleDigest)
	}
	if gotIndexDigest != indexDigest {
		t.Fatalf("emitted %s digest = %q, want %q", oci.FactKindIndex, gotIndexDigest, indexDigest)
	}
	if seenTags["v1-single"] != singleDigest || seenTags["v2-multi"] != indexDigest {
		t.Fatalf("tag observations = %v, want v1-single=%q v2-multi=%q", seenTags, singleDigest, indexDigest)
	}

	// Verify public.ecr.aws and custom/proxy hosts stay on *distribution.Client
	// and fetch manifests over OCI Distribution directly without BatchGetImage.
	allowDistManifest.Store(true)
	for _, host := range []string{ecr.PublicRegistryHost, "ecr-proxy.example.com"} {
		client, err := factory.Client(context.Background(), runtime.TargetConfig{
			Provider:   oci.ProviderECR,
			Registry:   host,
			Region:     "us-east-1",
			Repository: "team/api",
		})
		if err != nil {
			t.Fatalf("Client(%s) error = %v", host, err)
		}
		if _, ok := client.(*distribution.Client); !ok {
			t.Fatalf("Client(%s) = %T, want *distribution.Client", host, client)
		}
		resp, err := client.GetManifest(context.Background(), "team/api", "v1-single")
		if err != nil {
			t.Fatalf("GetManifest(%s) error = %v", host, err)
		}
		if resp.Digest != singleDigest || !strings.EqualFold(resp.MediaType, oci.MediaTypeOCIImageManifest) {
			t.Fatalf("GetManifest(%s) = (digest=%q mediaType=%q), want (%q, %q)", host, resp.Digest, resp.MediaType, singleDigest, oci.MediaTypeOCIImageManifest)
		}
	}
	if batchGetCalls.Load() != 2 {
		t.Fatalf("BatchGetImage calls after public/proxy fetches = %d, want 2", batchGetCalls.Load())
	}
	if distManifestCalls.Load() != 2 {
		t.Fatalf("Distribution manifest calls for public/proxy = %d, want 2", distManifestCalls.Load())
	}
}
