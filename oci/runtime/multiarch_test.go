// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"fmt"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
	ociregistryv1 "github.com/eshu-hq/eshu-sdk/factschema/ociregistry/v1"
)

const multiarchBaseDigest = "sha256:5555555555555555555555555555555555555555555555555555555555555555"

type multiarchFixture struct {
	client      *mapRegistryClient
	indexDigest string
	amd64       string
	arm64       string
	amd64Config string
	arm64Config string
}

func newMultiarchFixture(t *testing.T) multiarchFixture {
	t.Helper()
	client := newMapRegistryClient()
	labels := func(revision string) map[string]any {
		return map[string]any{
			ociregistryv1.AnnotationSource:     "https://github.com/team/api",
			ociregistryv1.AnnotationRevision:   revision,
			ociregistryv1.AnnotationBaseName:   "docker.io/library/alpine:3.20",
			ociregistryv1.AnnotationBaseDigest: multiarchBaseDigest,
			"com.example.build-secret":         "do-not-leak",
		}
	}
	amd64, amd64Config := client.addImage(t, "", map[string]any{
		"created": "2026-12-01T00:00:00Z", "os": "linux", "architecture": "amd64",
		"config": map[string]any{"Labels": labels("rev-amd64")},
	}, nil)
	arm64, arm64Config := client.addImage(t, "", map[string]any{
		"created": "2026-12-01T00:00:01Z", "os": "linux", "architecture": "arm64", "variant": "v8",
		"config": map[string]any{"Labels": labels("rev-arm64")},
	}, map[string]string{ociregistryv1.AnnotationCreated: "2026-12-01T00:00:02Z"})
	index := map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageIndex,
		"annotations": map[string]string{
			ociregistryv1.AnnotationSource:  "https://github.com/team/api",
			ociregistryv1.AnnotationVendor:  "Example",
			"com.example.pipeline-internal": "do-not-leak",
		},
		"manifests": []any{
			map[string]any{"mediaType": oci.MediaTypeOCIImageManifest, "digest": amd64, "size": 500, "platform": map[string]any{"os": "linux", "architecture": "amd64"}},
			map[string]any{"mediaType": oci.MediaTypeOCIImageManifest, "digest": arm64, "size": 500, "platform": map[string]any{"os": "linux", "architecture": "arm64", "variant": "v8"}},
		},
	}
	indexDigest := client.addManifest(t, "v1", oci.MediaTypeOCIImageIndex, index)
	client.tags = []string{"v1"}
	return multiarchFixture{client: client, indexDigest: indexDigest, amd64: amd64, arm64: arm64, amd64Config: amd64Config, arm64Config: arm64Config}
}

func collectOnce(t *testing.T, source Source) ScanResult {
	t.Helper()
	collected, ok, err := source.Next(context.Background())
	if err != nil {
		t.Fatalf("Next() error = %v", err)
	}
	if !ok {
		t.Fatal("Next() ok = false, want a scan result")
	}
	return collected
}

func TestSourceResolvesMultiArchChildManifests(t *testing.T) {
	t.Parallel()

	fixture := newMultiarchFixture(t)
	collected := collectOnce(t, runtimeTestSource(fixture.client))
	assertUniqueStableKeys(t, collected.Facts)

	index := factByDigest(t, collected.Facts, oci.FactKindIndex, fixture.indexDigest)
	if index.Payload["source_repository"] != "https://github.com/team/api" || index.Payload["vendor"] != "Example" {
		t.Fatalf("index provenance = %#v", index.Payload)
	}
	annotations, _ := index.Payload["annotations"].(map[string]string)
	if annotations["com.example.pipeline-internal"] != oci.RedactedValue {
		t.Fatalf("index annotations = %#v, want non-allowlisted value redacted", annotations)
	}
	platforms := platformManifests(index.Payload)
	if len(platforms) != 2 {
		t.Fatalf("platform_manifests = %#v, want 2", index.Payload["platform_manifests"])
	}
	arm := platforms[1]
	for key, want := range map[string]string{
		"digest": fixture.arm64, "os": "linux", "architecture": "arm64", "variant": "v8",
		"config_digest": fixture.arm64Config, "created": "2026-12-01T00:00:01Z",
		"source_repository": "https://github.com/team/api", "source_revision": "rev-arm64",
		"base_image_name": "docker.io/library/alpine:3.20", "base_image_digest": multiarchBaseDigest,
	} {
		if arm[key] != want {
			t.Errorf("platform_manifests[1][%q] = %#v, want %q", key, arm[key], want)
		}
	}

	for digest, want := range map[string]map[string]string{
		fixture.amd64: {"os": "linux", "architecture": "amd64", "created": "2026-12-01T00:00:00Z", "source_revision": "rev-amd64"},
		fixture.arm64: {"os": "linux", "architecture": "arm64", "variant": "v8", "created": "2026-12-01T00:00:01Z", "source_revision": "rev-arm64"},
	} {
		child := factByDigest(t, collected.Facts, oci.FactKindManifest, digest)
		for key, value := range want {
			if child.Payload[key] != value {
				t.Errorf("child %s payload[%q] = %#v, want %q", digest, key, child.Payload[key], value)
			}
		}
		if child.Payload["source_tag"] != "" {
			t.Errorf("child %s source_tag = %#v, want blank for an untagged child", digest, child.Payload["source_tag"])
		}
		labels, _ := child.Payload["config_labels"].(map[string]string)
		if labels["com.example.build-secret"] != oci.RedactedValue || labels[ociregistryv1.AnnotationBaseDigest] != multiarchBaseDigest {
			t.Errorf("child %s config_labels = %#v", digest, labels)
		}
	}
	for _, config := range []string{fixture.amd64Config, fixture.arm64Config} {
		factByDigest(t, collected.Facts, oci.FactKindDescriptor, config)
	}
	for _, digest := range []string{fixture.indexDigest, fixture.amd64, fixture.arm64} {
		if got := fixture.client.callCount("referrers:" + digest); got != 1 {
			t.Errorf("referrers calls for %s = %d, want 1", digest, got)
		}
	}
	for _, fact := range collected.Facts {
		if containsValue(fact.Payload, "do-not-leak") {
			t.Fatalf("fact %s leaked a non-allowlisted value: %#v", fact.Kind, fact.Payload)
		}
	}
}

func TestSourceKeepsSourceTagWhenTagNamesChildDigest(t *testing.T) {
	t.Parallel()

	fixture := newMultiarchFixture(t)
	fixture.client.manifests["arm-only"] = fixture.client.manifests[fixture.arm64]
	fixture.client.tags = []string{"arm-only", "v1"}
	collected := collectOnce(t, runtimeTestSource(fixture.client))
	assertUniqueStableKeys(t, collected.Facts)

	child := factByDigest(t, collected.Facts, oci.FactKindManifest, fixture.arm64)
	if child.Payload["source_tag"] != "arm-only" {
		t.Fatalf("source_tag = %#v, want the tag that names the child directly", child.Payload["source_tag"])
	}
	manifests := 0
	for _, fact := range factsOfKind(collected.Facts, oci.FactKindManifest) {
		if fact.Payload["digest"] == fixture.arm64 {
			manifests++
		}
	}
	if manifests != 1 {
		t.Fatalf("arm64 manifest facts = %d, want 1", manifests)
	}
	factByDigest(t, collected.Facts, oci.FactKindDescriptor, fixture.arm64Config)
}

func TestSourceReportsUnfetchableChildAsScopedWarning(t *testing.T) {
	t.Parallel()

	fixture := newMultiarchFixture(t)
	fixture.client.manifestErrs[fixture.arm64] = registryHTTPError(404)
	collected := collectOnce(t, runtimeTestSource(fixture.client))

	index := factByDigest(t, collected.Facts, oci.FactKindIndex, fixture.indexDigest)
	platforms := platformManifests(index.Payload)
	if len(platforms) != 2 {
		t.Fatalf("platform_manifests = %#v, want the selector for the missing child kept", platforms)
	}
	arm := platforms[1]
	if arm["architecture"] != "arm64" || arm["config_digest"] != nil {
		t.Fatalf("unfetched child summary = %#v, want platform selector only", arm)
	}
	warning := warningWithDigest(t, collected.Facts, oci.WarningMissingManifestDigest, fixture.arm64)
	if warning.Payload["repository_id"] != "oci-registry://ghcr.io/team/api" {
		t.Fatalf("warning = %#v", warning.Payload)
	}
	for _, fact := range factsOfKind(collected.Facts, oci.FactKindManifest) {
		if fact.Payload["digest"] == fixture.arm64 {
			t.Fatal("unfetchable child emitted a manifest fact")
		}
	}
	factByDigest(t, collected.Facts, oci.FactKindManifest, fixture.amd64)
}

func TestSourceBoundsChildManifestFetches(t *testing.T) {
	t.Parallel()

	client := newMapRegistryClient()
	children := make([]any, 0, maxChildManifestsPerIndex+3)
	for i := range maxChildManifestsPerIndex + 3 {
		digest, _ := client.addImage(t, "", map[string]any{"os": "linux", "architecture": fmt.Sprintf("arch%d", i)}, nil)
		children = append(children, map[string]any{
			"mediaType": oci.MediaTypeOCIImageManifest, "digest": digest, "size": 10,
			"platform": map[string]any{"os": "linux", "architecture": fmt.Sprintf("arch%d", i)},
		})
	}
	indexDigest := client.addManifest(t, "v1", oci.MediaTypeOCIImageIndex, map[string]any{
		"schemaVersion": 2, "mediaType": oci.MediaTypeOCIImageIndex, "manifests": children,
	})
	client.tags = []string{"v1"}
	collected := collectOnce(t, runtimeTestSource(client))

	index := factByDigest(t, collected.Facts, oci.FactKindIndex, indexDigest)
	platforms := platformManifests(index.Payload)
	if len(platforms) != maxChildManifestsPerIndex+3 {
		t.Fatalf("platform_manifests = %d, want every child selector", len(platforms))
	}
	fetched := 0
	for _, call := range client.calls {
		if len(call) > len("manifest:sha256:") && call[:len("manifest:sha256:")] == "manifest:sha256:" {
			fetched++
		}
	}
	if fetched != maxChildManifestsPerIndex {
		t.Fatalf("child manifest fetches = %d, want %d", fetched, maxChildManifestsPerIndex)
	}
}

func TestSourceBoundsNestedIndexDepth(t *testing.T) {
	t.Parallel()

	client := newMapRegistryClient()
	leaf, _ := client.addImage(t, "", map[string]any{"os": "linux", "architecture": "amd64"}, nil)
	inner := leaf
	for range maxIndexDepth + 1 {
		inner = client.addManifest(t, "", oci.MediaTypeOCIImageIndex, map[string]any{
			"schemaVersion": 2, "mediaType": oci.MediaTypeOCIImageIndex,
			"manifests": []any{map[string]any{"mediaType": mediaTypeOf(client, inner), "digest": inner, "size": 10}},
		})
	}
	client.manifests["v1"] = client.manifests[inner]
	client.tags = []string{"v1"}
	collected := collectOnce(t, runtimeTestSource(client))

	if got := len(factsOfKind(collected.Facts, oci.FactKindIndex)); got != maxIndexDepth+1 {
		t.Fatalf("index facts = %d, want %d (top level plus bounded nested indexes)", got, maxIndexDepth+1)
	}
	if client.callCount("manifest:"+leaf) != 0 {
		t.Fatal("leaf below the depth bound was fetched")
	}
}

func mediaTypeOf(client *mapRegistryClient, digest string) string {
	return client.manifests[digest].MediaType
}

func warningWithDigest(t *testing.T, facts []sdk.Fact, code, digest string) sdk.Fact {
	t.Helper()
	for _, fact := range factsOfKind(facts, oci.FactKindWarning) {
		if fact.Payload["warning_code"] == code && fact.Payload["digest"] == digest {
			return fact
		}
	}
	t.Fatalf("no %s warning for digest %q in %d facts", code, digest, len(facts))
	return sdk.Fact{}
}

func containsValue(value any, needle string) bool {
	switch typed := value.(type) {
	case string:
		return typed == needle
	case map[string]any:
		for _, item := range typed {
			if containsValue(item, needle) {
				return true
			}
		}
	case map[string]string:
		for _, item := range typed {
			if item == needle {
				return true
			}
		}
	case []any:
		for _, item := range typed {
			if containsValue(item, needle) {
				return true
			}
		}
	case []map[string]any:
		for _, item := range typed {
			if containsValue(item, needle) {
				return true
			}
		}
	}
	return false
}

func platformManifests(payload map[string]any) []map[string]any {
	platforms, _ := payload["platform_manifests"].([]map[string]any)
	return platforms
}
