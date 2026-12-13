// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

func registryHTTPError(status int) error {
	return regfail.RegistryHTTPFailure("oci", "", "get_manifest", status, httpx.HTTPError{
		Provider:   "oci",
		StatusCode: status,
		Operation:  "get_manifest",
	})
}

func TestSourceEmitsScopedWarningForDeterministicTagFailure(t *testing.T) {
	t.Parallel()

	for name, failure := range map[string]error{
		"not found":   registryHTTPError(404),
		"forbidden":   registryHTTPError(403),
		"oversized":   fmt.Errorf("get manifest: %w", distribution.ErrResponseTooLarge),
		"bad request": registryHTTPError(400),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := newMapRegistryClient()
			good, _ := client.addImage(t, "good", map[string]any{"os": "linux", "architecture": "amd64"}, nil)
			client.manifestErrs["broken"] = failure
			client.tags = []string{"broken", "good"}
			collected := collectOnce(t, runtimeTestSource(client))

			factByDigest(t, collected.Facts, oci.FactKindManifest, good)
			tags := factsOfKind(collected.Facts, oci.FactKindTagObservation)
			if len(tags) != 1 || tags[0].Payload["tag"] != "good" {
				t.Fatalf("tag observations = %#v, want only the readable tag", tags)
			}
			warning := warningWithDigest(t, collected.Facts, oci.WarningMissingManifestDigest, "")
			message, _ := warning.Payload["message"].(string)
			if !strings.Contains(message, "broken") {
				t.Fatalf("warning message = %q, want the failed reference named", message)
			}
			if collected.Generation.FreshnessHint == "" {
				t.Fatal("freshness hint is blank")
			}
		})
	}
}

func TestSourceTagFailureChangesFreshnessHint(t *testing.T) {
	t.Parallel()

	healthy := newMapRegistryClient()
	healthy.addImage(t, "good", map[string]any{"os": "linux"}, nil)
	healthy.addImage(t, "other", map[string]any{"os": "linux", "architecture": "arm64"}, nil)
	healthy.tags = []string{"good", "other"}
	degraded := newMapRegistryClient()
	degraded.addImage(t, "good", map[string]any{"os": "linux"}, nil)
	degraded.manifestErrs["other"] = registryHTTPError(404)
	degraded.tags = []string{"good", "other"}

	first := collectOnce(t, runtimeTestSource(healthy))
	second := collectOnce(t, runtimeTestSource(degraded))
	if first.Generation.FreshnessHint == second.Generation.FreshnessHint {
		t.Fatal("a per-tag manifest failure kept the healthy freshness hint")
	}
}

func TestSourceSkipsTargetOnTransientTagFailure(t *testing.T) {
	t.Parallel()

	client := newMapRegistryClient()
	client.addImage(t, "good", map[string]any{"os": "linux"}, nil)
	client.manifestErrs["flaky"] = registryHTTPError(503)
	client.tags = []string{"flaky", "good"}
	source := runtimeTestSource(client)

	_, ok, err := source.Next(context.Background())
	if err != nil {
		t.Fatalf("Next() error = %v, want the transient failure skipped for retry", err)
	}
	if ok {
		t.Fatal("Next() ok = true, want the target skipped so the whole repository is retried")
	}
}

func TestSourceAbortsTagLoopOnCancellation(t *testing.T) {
	t.Parallel()

	client := newMapRegistryClient()
	client.manifestErrs["v1"] = regfail.RegistryTransportFailure("oci", "", "get_manifest", context.Canceled)
	client.tags = []string{"v1"}
	source := runtimeTestSource(client)

	_, _, err := source.Next(context.Background())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Next() error = %v, want cancellation propagated", err)
	}
}

func TestSourceEmitsWarningForUnparseableManifest(t *testing.T) {
	t.Parallel()

	client := newMapRegistryClient()
	client.manifests["bad"] = distribution.ManifestResponse{Body: []byte("{not json"), Digest: "sha256:" + strings.Repeat("e", 64), MediaType: oci.MediaTypeOCIImageManifest}
	client.tags = []string{"bad"}
	collected := collectOnce(t, runtimeTestSource(client))

	warning := warningWithDigest(t, collected.Facts, oci.WarningMissingManifestDigest, "")
	if message, _ := warning.Payload["message"].(string); !strings.Contains(message, "bad") {
		t.Fatalf("warning message = %q", message)
	}
	if len(factsOfKind(collected.Facts, oci.FactKindTagObservation)) != 0 {
		t.Fatal("unparseable manifest still emitted a tag observation")
	}
}

func TestSourceUsesTagSchemaReferrerPath(t *testing.T) {
	t.Parallel()

	client := newMapRegistryClient()
	digest, _ := client.addImage(t, "v1", map[string]any{"os": "linux"}, nil)
	referrer := "sha256:" + strings.Repeat("9", 64)
	client.referrers[digest] = distribution.ReferrersResponse{
		Referrers: []oci.Descriptor{{Digest: referrer, MediaType: oci.MediaTypeOCIImageManifest, ArtifactType: "application/vnd.dev.cosign.simplesigning.v1+json"}},
		TagSchema: true,
	}
	client.tags = []string{"v1"}
	collected := collectOnce(t, runtimeTestSource(client))

	referrers := factsOfKind(collected.Facts, oci.FactKindReferrer)
	if len(referrers) != 1 {
		t.Fatalf("referrer facts = %d, want 1", len(referrers))
	}
	if got := referrers[0].Payload["source_api_path"]; got != "/v2/<repository>/manifests/<alg>-<hex>" {
		t.Fatalf("source_api_path = %#v, want the tag schema path", got)
	}
}

func TestSourcePreservesTopLevelManifestAnnotationsSubjectAndArtifactType(t *testing.T) {
	t.Parallel()

	client := newMapRegistryClient()
	subject := "sha256:" + strings.Repeat("7", 64)
	configBody := mustJSON(t, map[string]any{"os": "linux", "architecture": "amd64", "created": "2026-12-03T00:00:00Z"})
	configDigest := contentDigest(configBody)
	client.blobs[configDigest] = configBody
	digest := client.addManifest(t, "sbom", oci.MediaTypeOCIImageManifest, map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageManifest,
		"artifactType":  "application/spdx+json",
		"config":        map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": configDigest, "size": len(configBody)},
		"subject":       map[string]any{"mediaType": oci.MediaTypeOCIImageManifest, "digest": subject, "size": 99},
		"annotations": map[string]string{
			"org.opencontainers.image.licenses": "MIT",
			"com.example.private":               "do-not-leak",
		},
	})
	client.tags = []string{"sbom"}
	collected := collectOnce(t, runtimeTestSource(client))

	manifest := factByDigest(t, collected.Facts, oci.FactKindManifest, digest)
	if manifest.Payload["artifact_type"] != "application/spdx+json" || manifest.Payload["licenses"] != "MIT" {
		t.Fatalf("manifest payload = %#v", manifest.Payload)
	}
	if manifest.Payload["created"] != "2026-12-03T00:00:00Z" || manifest.Payload["os"] != "linux" {
		t.Fatalf("manifest config fields = %#v", manifest.Payload)
	}
	subjectPayload, _ := manifest.Payload["subject"].(map[string]any)
	if subjectPayload["digest"] != subject {
		t.Fatalf("subject = %#v", manifest.Payload["subject"])
	}
	if containsValue(manifest.Payload, "do-not-leak") {
		t.Fatalf("manifest leaked a non-allowlisted annotation: %#v", manifest.Payload)
	}
}
