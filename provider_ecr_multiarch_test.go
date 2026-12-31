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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/ecr"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
)

func marshaledManifestWithMediaType(t *testing.T, mediaType, configDigest, layerDigest string) (string, string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     mediaType,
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
		t.Fatalf("json.Marshal(manifest %s) error = %v", mediaType, err)
	}
	sum := sha256.Sum256(raw)
	return string(raw), "sha256:" + hex.EncodeToString(sum[:])
}

func marshaledIndexWithMediaType(t *testing.T, mediaType, childMediaType, amd64Digest, arm64Digest string) (string, string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     mediaType,
		"manifests": []map[string]any{
			{
				"mediaType": childMediaType,
				"digest":    amd64Digest,
				"size":      512,
				"platform": map[string]any{
					"os":           "linux",
					"architecture": "amd64",
				},
			},
			{
				"mediaType": childMediaType,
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
		t.Fatalf("json.Marshal(index %s) error = %v", mediaType, err)
	}
	sum := sha256.Sum256(raw)
	return string(raw), "sha256:" + hex.EncodeToString(sum[:])
}

func TestProviderFactoryAndRuntimeSourceECRSingleAndMultiArch(t *testing.T) {
	const (
		accountID    = "123456789012"
		cfgDigest1   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		layerDigest1 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		cfgDigest2   = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		layerDigest2 = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	)

	ociSingleBody, ociSingleDigest := marshaledManifestWithMediaType(t, oci.MediaTypeOCIImageManifest, cfgDigest1, layerDigest1)
	dockerSingleBody, dockerSingleDigest := marshaledManifestWithMediaType(t, oci.MediaTypeDockerImageManifest, cfgDigest2, layerDigest2)
	// The index and the manifest list share two real, content-addressed
	// platform children, which the runtime fetches by digest.
	amd64Body, amd64Digest := marshaledManifestWithMediaType(t, oci.MediaTypeOCIImageManifest, cfgDigest2, layerDigest1)
	arm64Body, arm64Digest := marshaledManifestWithMediaType(t, oci.MediaTypeOCIImageManifest, cfgDigest1, layerDigest2)
	ociIndexBody, ociIndexDigest := marshaledIndexWithMediaType(t, oci.MediaTypeOCIImageIndex, oci.MediaTypeOCIImageManifest, amd64Digest, arm64Digest)
	dockerListBody, dockerListDigest := marshaledIndexWithMediaType(t, oci.MediaTypeDockerManifestList, oci.MediaTypeDockerImageManifest, amd64Digest, arm64Digest)

	type manifestFixture struct {
		body      string
		mediaType string
	}
	manifests := map[string]manifestFixture{
		"v1-oci-single":    {body: ociSingleBody, mediaType: oci.MediaTypeOCIImageManifest},
		"v2-docker-single": {body: dockerSingleBody, mediaType: oci.MediaTypeDockerImageManifest},
		"v3-oci-index":     {body: ociIndexBody, mediaType: oci.MediaTypeOCIImageIndex},
		"v4-docker-list":   {body: dockerListBody, mediaType: oci.MediaTypeDockerManifestList},
		amd64Digest:        {body: amd64Body, mediaType: oci.MediaTypeOCIImageManifest},
		arm64Digest:        {body: arm64Body, mediaType: oci.MediaTypeOCIImageManifest},
	}

	var distManifestCalls atomic.Int32
	distServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/v2/team/api/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"team/api","tags":["v1-oci-single","v2-docker-single","v3-oci-index","v4-docker-list"]}`))
		case strings.HasPrefix(r.URL.Path, "/v2/team/api/manifests/"):
			distManifestCalls.Add(1)
			ref := strings.TrimPrefix(r.URL.Path, "/v2/team/api/manifests/")
			fixture, ok := manifests[ref]
			if !ok {
				t.Errorf("unexpected manifest ref %q", ref)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			// Deliberately omit Docker-Content-Digest to mirror private ECR.
			w.Header().Set("Content-Type", fixture.mediaType)
			_, _ = w.Write([]byte(fixture.body))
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
			_, _ = w.Write([]byte(`{"imageDetails":[{"imageTags":["v1-oci-single"],"imagePushedAt":1700000001},{"imageTags":["v2-docker-single"],"imagePushedAt":1700000002},{"imageTags":["v3-oci-index"],"imagePushedAt":1700000003},{"imageTags":["v4-docker-list"],"imagePushedAt":1700000004}]}`))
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
	// Four tags plus the two shared platform children, each fetched once.
	if distManifestCalls.Load() != 6 {
		t.Fatalf("Distribution manifest calls for private ECR = %d, want 6", distManifestCalls.Load())
	}

	seenManifests := map[string]bool{}
	seenIndexes := map[string]bool{}
	seenTags := map[string]string{}
	for _, fact := range collected.Facts {
		switch fact.Kind {
		case oci.FactKindWarning:
			t.Fatalf("unexpected warning fact: %+v", fact.Payload)
		case oci.FactKindManifest:
			digest, _ := fact.Payload["digest"].(string)
			seenManifests[digest] = true
		case oci.FactKindIndex:
			digest, _ := fact.Payload["digest"].(string)
			seenIndexes[digest] = true
		case oci.FactKindTagObservation:
			tag, _ := fact.Payload["tag"].(string)
			digest, _ := fact.Payload["resolved_digest"].(string)
			seenTags[tag] = digest
		}
	}

	if !seenManifests[ociSingleDigest] || !seenManifests[dockerSingleDigest] {
		t.Fatalf("emitted manifests = %v, want %q and %q", seenManifests, ociSingleDigest, dockerSingleDigest)
	}
	if !seenManifests[amd64Digest] || !seenManifests[arm64Digest] {
		t.Fatalf("emitted manifests = %v, want platform children %q and %q", seenManifests, amd64Digest, arm64Digest)
	}
	if !seenIndexes[ociIndexDigest] || !seenIndexes[dockerListDigest] {
		t.Fatalf("emitted indexes = %v, want %q and %q", seenIndexes, ociIndexDigest, dockerListDigest)
	}
	wantTags := map[string]string{
		"v1-oci-single":    ociSingleDigest,
		"v2-docker-single": dockerSingleDigest,
		"v3-oci-index":     ociIndexDigest,
		"v4-docker-list":   dockerListDigest,
	}
	for tag, wantDigest := range wantTags {
		if got := seenTags[tag]; got != wantDigest {
			t.Fatalf("tag %q digest = %q, want %q", tag, got, wantDigest)
		}
	}

	// Verify public.ecr.aws and custom/proxy hosts stay on bare *distribution.Client
	// and do not synthesize digests when Docker-Content-Digest is omitted.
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
		resp, err := client.GetManifest(context.Background(), "team/api", "v1-oci-single")
		if err != nil {
			t.Fatalf("GetManifest(%s) error = %v", host, err)
		}
		if resp.Digest != "" {
			t.Fatalf("GetManifest(%s) Digest = %q, want empty on unwrapped Distribution client", host, resp.Digest)
		}
	}
	if distManifestCalls.Load() != 8 {
		t.Fatalf("Distribution manifest calls after public/proxy fetches = %d, want 8", distManifestCalls.Load())
	}
}
