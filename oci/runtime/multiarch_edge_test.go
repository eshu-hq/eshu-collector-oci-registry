// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

func TestSourceKeepsSourceTagWhenChildIsDescribedFirst(t *testing.T) {
	t.Parallel()

	fixture := newMultiarchFixture(t)
	fixture.client.manifests["arm-only"] = fixture.client.manifests[fixture.arm64]
	// Configured references keep their order, so the index (and its child)
	// is described before the tag that names the child directly.
	collected := collectOnce(t, runtimeTestSource(fixture.client, "v1", "arm-only"))
	assertUniqueStableKeys(t, collected.Facts)

	child := factByDigest(t, collected.Facts, oci.FactKindManifest, fixture.arm64)
	if child.Payload["source_tag"] != "arm-only" {
		t.Fatalf("source_tag = %#v, want the tag that names the child directly", child.Payload["source_tag"])
	}
	factByDigest(t, collected.Facts, oci.FactKindDescriptor, fixture.arm64Config)
	if got := fixture.client.callCount("manifest:" + fixture.arm64); got != 1 {
		t.Fatalf("child digest fetches = %d, want 1", got)
	}
}

func TestSourceFetchesSharedUnavailableChildOnce(t *testing.T) {
	t.Parallel()

	fixture := newMultiarchFixture(t)
	fixture.client.manifestErrs[fixture.arm64] = registryHTTPError(404)
	second := fixture.client.addManifest(t, "v2", oci.MediaTypeOCIImageIndex, map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageIndex,
		"manifests": []any{
			map[string]any{"mediaType": oci.MediaTypeOCIImageManifest, "digest": fixture.arm64, "size": 500},
			map[string]any{"mediaType": oci.MediaTypeOCIImageManifest, "digest": fixture.amd64, "size": 500},
		},
	})
	fixture.client.tags = []string{"v1", "v2"}
	collected := collectOnce(t, runtimeTestSource(fixture.client))

	if got := fixture.client.callCount("manifest:" + fixture.arm64); got != 1 {
		t.Fatalf("unavailable child fetches = %d, want 1", got)
	}
	if got := fixture.client.callCount("manifest:" + fixture.amd64); got != 1 {
		t.Fatalf("shared child fetches = %d, want 1", got)
	}
	index := factByDigest(t, collected.Facts, oci.FactKindIndex, second)
	platforms := platformManifests(index.Payload)
	if len(platforms) != 2 || platforms[1]["source_revision"] != "rev-amd64" {
		t.Fatalf("second index platform_manifests = %#v, want the cached child summary", platforms)
	}
	warnings := 0
	for _, fact := range factsOfKind(collected.Facts, oci.FactKindWarning) {
		if fact.Payload["digest"] == fixture.arm64 && fact.Payload["warning_code"] == oci.WarningMissingManifestDigest {
			warnings++
		}
	}
	if warnings != 1 {
		t.Fatalf("child warnings = %d, want 1", warnings)
	}
}

func TestSourceFailsClosedOnChildDigestMismatch(t *testing.T) {
	t.Parallel()

	fixture := newMultiarchFixture(t)
	mismatched := fixture.client.manifests[fixture.arm64]
	mismatched.Digest = "sha256:" + strings.Repeat("d", 64)
	fixture.client.manifests[fixture.arm64] = mismatched
	source := runtimeTestSource(fixture.client)

	_, _, err := source.Next(context.Background())
	if !errors.Is(err, distribution.ErrDigestIntegrity) {
		t.Fatalf("Next() error = %v, want a fail-closed digest integrity error", err)
	}
}

// TestSourceFailsClosedOnChildBodyDigestMismatch proves a child fetched by
// digest is verified against its body, not only the registry's digest header:
// a registry that omits Docker-Content-Digest, or echoes the requested digest,
// must not attach a substituted body's platform or provenance to that digest.
func TestSourceFailsClosedOnChildBodyDigestMismatch(t *testing.T) {
	t.Parallel()

	for name, header := range map[string]func(requested string) string{
		"no digest header":       func(string) string { return "" },
		"echoed digest header":   func(requested string) string { return requested },
		"uppercase echoed value": func(requested string) string { return strings.ToUpper(requested) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fixture := newMultiarchFixture(t)
			substituted := fixture.client.manifests[fixture.arm64]
			substituted.Body = append([]byte(nil), fixture.client.manifests[fixture.amd64].Body...)
			substituted.Digest = header(fixture.arm64)
			fixture.client.manifests[fixture.arm64] = substituted
			source := runtimeTestSource(fixture.client)

			_, _, err := source.Next(context.Background())
			if !errors.Is(err, distribution.ErrDigestIntegrity) {
				t.Fatalf("Next() error = %v, want a fail-closed digest integrity error", err)
			}
		})
	}
}

func TestSourceFailsClosedOnTaggedDigestIntegrityError(t *testing.T) {
	t.Parallel()

	client := newMapRegistryClient()
	client.addImage(t, "good", map[string]any{"os": "linux"}, nil)
	client.manifestErrs["tampered"] = errors.Join(errors.New("ecr manifest body does not match"), distribution.ErrDigestIntegrity)
	client.tags = []string{"good", "tampered"}
	source := runtimeTestSource(client)

	_, _, err := source.Next(context.Background())
	if !errors.Is(err, distribution.ErrDigestIntegrity) {
		t.Fatalf("Next() error = %v, want the integrity failure to abort the scan", err)
	}
}

func TestSourceSkipsMalformedIndexEntries(t *testing.T) {
	t.Parallel()

	client := newMapRegistryClient()
	good, _ := client.addImage(t, "", map[string]any{"os": "linux", "architecture": "amd64"}, nil)
	indexDigest := client.addManifest(t, "v1", oci.MediaTypeOCIImageIndex, map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageIndex,
		"manifests": []any{
			map[string]any{"mediaType": oci.MediaTypeOCIImageManifest, "digest": "not-a-digest", "size": 1},
			map[string]any{"mediaType": "application/vnd.example.blob", "digest": "sha256:" + strings.Repeat("c", 64), "size": 1},
			map[string]any{"mediaType": oci.MediaTypeOCIImageManifest, "digest": good, "size": 1},
		},
	})
	client.tags = []string{"v1"}
	collected := collectOnce(t, runtimeTestSource(client))

	index := factByDigest(t, collected.Facts, oci.FactKindIndex, indexDigest)
	if got := len(platformManifests(index.Payload)); got != 3 {
		t.Fatalf("platform_manifests = %d, want one summary per index entry", got)
	}
	factByDigest(t, collected.Facts, oci.FactKindManifest, good)
	if client.callCount("manifest:not-a-digest") != 0 {
		t.Fatal("malformed child digest was fetched")
	}
}

func TestSourceDiscoveryScanResolvesChildren(t *testing.T) {
	t.Parallel()

	fixture := newMultiarchFixture(t)
	source := runtimeTestSource(fixture.client)
	facts, refDigests, err := source.buildFacts(context.Background(), fixture.client, source.Config.Targets[0], "collector", "generation", source.now(), []string{"v1"})
	if err != nil {
		t.Fatalf("buildFacts() error = %v", err)
	}
	if len(refDigests) != 1 || refDigests[0].digest != fixture.indexDigest {
		t.Fatalf("refDigests = %#v, want only the tagged index", refDigests)
	}
	factByDigest(t, facts, oci.FactKindManifest, fixture.amd64)
	factByDigest(t, facts, oci.FactKindManifest, fixture.arm64)
}

// TestSourceDoesNotReuseUnverifiedTaggedSummaryForChild proves an index child
// never inherits a summary cached from a tag fetch whose body does not hash
// to the digest the registry reported: the child is fetched by digest and
// verified, so a lying tag header cannot stamp another body's platform onto
// the index's platform_manifests.
func TestSourceDoesNotReuseUnverifiedTaggedSummaryForChild(t *testing.T) {
	t.Parallel()

	fixture := newMultiarchFixture(t)
	lying := fixture.client.manifests[fixture.amd64]
	lying.Digest = fixture.arm64
	fixture.client.manifests["lying"] = lying
	fixture.client.tags = []string{"lying", "v1"}
	source := runtimeTestSource(fixture.client)

	collected := collectOnce(t, source)
	assertUniqueStableKeys(t, collected.Facts)
	if got := fixture.client.callCount("manifest:" + fixture.arm64); got != 1 {
		t.Fatalf("arm64 child fetches = %d, want 1 verified fetch by digest", got)
	}
	index := factByDigest(t, collected.Facts, oci.FactKindIndex, fixture.indexDigest)
	for _, platform := range platformManifests(index.Payload) {
		if platform["digest"] == fixture.arm64 && platform["architecture"] != "arm64" {
			t.Fatalf("arm64 child summary architecture = %v, want arm64 from the verified body", platform["architecture"])
		}
	}
}
