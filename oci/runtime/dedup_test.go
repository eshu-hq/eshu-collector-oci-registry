// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

const (
	dedupManifestDigest1 = "sha256:1010101010101010101010101010101010101010101010101010101010101010"
	dedupManifestDigest2 = "sha256:2020202020202020202020202020202020202020202020202020202020202020"
	dedupIndexDigest     = "sha256:3030303030303030303030303030303030303030303030303030303030303030"
	dedupConfigDigest    = "sha256:4040404040404040404040404040404040404040404040404040404040404040"
	dedupSharedLayer     = "sha256:5050505050505050505050505050505050505050505050505050505050505050"
	dedupEmptyLayer      = "sha256:6060606060606060606060606060606060606060606060606060606060606060"
	dedupUniqueLayer     = "sha256:7070707070707070707070707070707070707070707070707070707070707070"
	dedupReferrerDigest  = "sha256:8080808080808080808080808080808080808080808080808080808080808080"
)

type dedupRegistryClient struct {
	tags          []string
	manifests     map[string]distribution.ManifestResponse
	blobs         map[string]distribution.BlobResponse
	blobErr       error
	referrers     map[string]distribution.ReferrersResponse
	referrersErr  error
	blobCalls     int
	referrerCalls int
}

func (c *dedupRegistryClient) Ping(context.Context) error { return nil }

func (c *dedupRegistryClient) ListTags(context.Context, string, int) (distribution.TagListResponse, error) {
	return distribution.TagListResponse{Tags: append([]string(nil), c.tags...), Complete: true}, nil
}

func (c *dedupRegistryClient) GetManifest(_ context.Context, _, ref string) (distribution.ManifestResponse, error) {
	return c.manifests[ref], nil
}

func (c *dedupRegistryClient) GetBlob(_ context.Context, _, digest string) (distribution.BlobResponse, error) {
	c.blobCalls++
	if c.blobErr != nil {
		return distribution.BlobResponse{}, c.blobErr
	}
	return c.blobs[digest], nil
}

func (c *dedupRegistryClient) ListReferrers(_ context.Context, _, digest string) (distribution.ReferrersResponse, error) {
	c.referrerCalls++
	if c.referrersErr != nil {
		return distribution.ReferrersResponse{}, c.referrersErr
	}
	return c.referrers[strings.ToLower(strings.TrimSpace(digest))], nil
}

func runtimeTestContract() sdk.Contract {
	kinds := oci.FactKinds()
	facts := make([]sdk.FactDeclaration, 0, len(kinds))
	for _, kind := range kinds {
		facts = append(facts, sdk.FactDeclaration{
			Kind:             kind,
			SchemaVersions:   []string{oci.SchemaVersion},
			SourceConfidence: []sdk.SourceConfidence{sdk.SourceConfidenceReported},
		})
	}
	return sdk.Contract{ProtocolVersion: sdk.ProtocolVersionV1Alpha1, Facts: facts}
}

func validateScanResult(t *testing.T, collected ScanResult, instanceID string) sdk.ValidationReport {
	t.Helper()
	claim := sdk.Claim{
		ComponentID:   "dev.eshu.collector.oci-registry",
		InstanceID:    instanceID,
		CollectorKind: oci.CollectorKind,
		SourceSystem:  oci.SourceSystem,
		Scope:         sdk.Scope{ID: collected.ScopeID, Kind: collected.ScopeKind},
		SourceRunID:   "run-dedup",
		GenerationID:  collected.Generation.ID,
		WorkItemID:    "work-dedup",
		FencingToken:  "11",
		Attempt:       1,
		Deadline:      collected.Generation.ObservedAt.Add(time.Hour).UTC(),
		ConfigHandle:  "component-config:oci-registry",
	}
	res := sdk.Result{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		State:           sdk.ResultComplete,
		Claim:           claim,
		Generation: sdk.Generation{
			ID:              collected.Generation.ID,
			ObservedAt:      collected.Generation.ObservedAt,
			FreshnessHint:   collected.Generation.FreshnessHint,
			TrustedDeletion: collected.Generation.TrustedDeletion,
		},
		Facts: collected.Facts,
		Statuses: []sdk.Status{{
			Class:     sdk.StatusComplete,
			FactCount: len(collected.Facts),
		}},
	}
	report, err := sdk.NewValidator(runtimeTestContract()).ValidateResult(res)
	if err != nil {
		t.Fatalf("ValidateResult() error = %v", err)
	}
	if report.DuplicateCount != 0 {
		t.Fatalf("ValidateResult() DuplicateCount = %d, want 0", report.DuplicateCount)
	}
	return report
}

func marshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

func newDedupSource(instanceID, repo string, client RegistryClient) Source {
	return Source{
		Config: Config{
			CollectorInstanceID: instanceID,
			Targets: []TargetConfig{{
				Provider:     oci.ProviderECR,
				Registry:     "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				Repository:   repo,
				TagLimit:     10,
				FencingToken: 11,
				SourceURI:    "https://123456789012.dkr.ecr.us-east-1.amazonaws.com/v2/" + repo,
			}},
		},
		ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) {
			return client, nil
		}),
		Clock: func() time.Time { return parityObservedAt },
	}
}

func TestSourceNextDeduplicatesSharedManifestDigest(t *testing.T) {
	t.Parallel()

	manifestBody := marshalJSON(t, map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageManifest,
		"config": map[string]any{
			"mediaType": "application/vnd.oci.image.config.v1+json",
			"digest":    dedupConfigDigest,
			"size":      256,
		},
		"layers": []map[string]any{{
			"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
			"digest":    dedupSharedLayer,
			"size":      1024,
		}},
	})
	resp := distribution.ManifestResponse{
		Digest:    dedupManifestDigest1,
		MediaType: oci.MediaTypeOCIImageManifest,
		Body:      manifestBody,
		SizeBytes: int64(len(manifestBody)),
	}
	respUpper := resp
	respUpper.Digest = strings.ToUpper(dedupManifestDigest1)

	runScan := func() (ScanResult, *dedupRegistryClient) {
		client := &dedupRegistryClient{
			tags: []string{"v1.0.0", "latest"},
			manifests: map[string]distribution.ManifestResponse{
				"latest": resp,
				"v1.0.0": respUpper,
			},
			blobs: map[string]distribution.BlobResponse{
				dedupConfigDigest: {
					Body:      configBlobBody(t, map[string]string{"org.opencontainers.image.source": "https://github.com/acme/service"}),
					MediaType: "application/vnd.oci.image.config.v1+json",
					Digest:    dedupConfigDigest,
					SizeBytes: 128,
				},
			},
			referrers: map[string]distribution.ReferrersResponse{
				dedupManifestDigest1: {
					Referrers: []oci.Descriptor{
						{
							Digest:       dedupReferrerDigest,
							MediaType:    oci.MediaTypeOCIImageManifest,
							SizeBytes:    128,
							ArtifactType: "application/vnd.in-toto+json",
						},
						{
							Digest:       dedupReferrerDigest,
							MediaType:    oci.MediaTypeOCIImageManifest,
							SizeBytes:    128,
							ArtifactType: "application/vnd.in-toto+json",
						},
					},
				},
			},
		}
		source := newDedupSource("oci-dedup-manifest-test", "team/api", client)
		collected, ok, err := source.Next(context.Background())
		if err != nil {
			t.Fatalf("Next() error = %v", err)
		}
		if !ok {
			t.Fatal("Next() ok = false, want true")
		}
		return collected, client
	}

	collected, client := runScan()
	validateScanResult(t, collected, "oci-dedup-manifest-test")

	if client.blobCalls != 1 {
		t.Fatalf("GetBlob calls = %d, want 1", client.blobCalls)
	}
	if client.referrerCalls != 1 {
		t.Fatalf("ListReferrers calls = %d, want 1", client.referrerCalls)
	}

	var tags []string
	var manifests []sdk.Fact
	var descriptors []sdk.Fact
	var referrers []sdk.Fact
	for _, fact := range collected.Facts {
		switch fact.Kind {
		case oci.FactKindTagObservation:
			tags = append(tags, fact.Payload["tag"].(string))
		case oci.FactKindManifest:
			manifests = append(manifests, fact)
		case oci.FactKindDescriptor:
			descriptors = append(descriptors, fact)
		case oci.FactKindReferrer:
			referrers = append(referrers, fact)
		}
	}
	if !slices.Equal(tags, []string{"latest", "v1.0.0"}) {
		t.Fatalf("tag observations = %v, want [latest v1.0.0]", tags)
	}
	if len(manifests) != 1 {
		t.Fatalf("manifest facts = %d, want 1", len(manifests))
	}
	if got := manifests[0].Payload["source_tag"]; got != "latest" {
		t.Fatalf("manifest source_tag = %v, want %q", got, "latest")
	}
	if len(descriptors) != 2 {
		t.Fatalf("descriptor facts = %d, want 2 (config + layer)", len(descriptors))
	}
	if len(referrers) != 1 {
		t.Fatalf("referrer facts = %d, want 1", len(referrers))
	}

	second, _ := runScan()
	if collected.Generation.FreshnessHint == "" || collected.Generation.FreshnessHint != second.Generation.FreshnessHint {
		t.Fatalf("FreshnessHint = %q vs %q, want non-empty identical hints", collected.Generation.FreshnessHint, second.Generation.FreshnessHint)
	}
}

func TestSourceNextDeduplicatesSharedImageIndexDigest(t *testing.T) {
	t.Parallel()

	// The platform child is content-addressed: the scan verifies a child
	// fetched by digest against its body.
	childBody := marshalJSON(t, map[string]any{"schemaVersion": 2, "mediaType": oci.MediaTypeOCIImageManifest})
	childDigest := contentDigest(childBody)
	indexBody := marshalJSON(t, map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageIndex,
		"manifests": []map[string]any{{
			"mediaType": oci.MediaTypeOCIImageManifest,
			"digest":    childDigest,
			"size":      512,
			"platform":  map[string]any{"os": "linux", "architecture": "amd64"},
		}},
	})
	resp := distribution.ManifestResponse{
		Digest:    dedupIndexDigest,
		MediaType: oci.MediaTypeOCIImageIndex,
		Body:      indexBody,
		SizeBytes: int64(len(indexBody)),
	}
	child := distribution.ManifestResponse{
		Digest:    childDigest,
		MediaType: oci.MediaTypeOCIImageManifest,
		Body:      childBody,
		SizeBytes: int64(len(childBody)),
	}

	for _, tc := range []struct {
		name         string
		referrersErr error
		wantWarnings int
		wantRefs     int
	}{
		{
			name:         "with referrer",
			wantWarnings: 0,
			wantRefs:     1,
		},
		{
			name:         "unsupported referrers api",
			referrersErr: regfail.RegistryHTTPFailure("ecr", "", "list_referrers", 404, nil),
			// One unsupported-referrers warning for the index and one for
			// its fetched platform child.
			wantWarnings: 2,
			wantRefs:     0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := &dedupRegistryClient{
				tags: []string{"v2.0.0", "latest"},
				manifests: map[string]distribution.ManifestResponse{
					"latest":    resp,
					"v2.0.0":    resp,
					childDigest: child,
				},
				referrers: map[string]distribution.ReferrersResponse{
					dedupIndexDigest: {
						Referrers: []oci.Descriptor{{
							Digest:       dedupReferrerDigest,
							MediaType:    oci.MediaTypeOCIImageManifest,
							SizeBytes:    128,
							ArtifactType: "application/vnd.in-toto+json",
						}},
					},
				},
				referrersErr: tc.referrersErr,
			}
			source := newDedupSource("oci-dedup-index-test", "team/multiarch", client)
			collected, ok, err := source.Next(context.Background())
			if err != nil {
				t.Fatalf("Next() error = %v", err)
			}
			if !ok {
				t.Fatal("Next() ok = false, want true")
			}
			validateScanResult(t, collected, "oci-dedup-index-test")

			// The shared index digest is described once across both tags;
			// its one platform child adds one per-platform referrers call.
			if client.referrerCalls != 2 {
				t.Fatalf("ListReferrers calls = %d, want 2 (index once, child once)", client.referrerCalls)
			}
			var tags []string
			var indexes, referrers, warnings int
			for _, fact := range collected.Facts {
				switch fact.Kind {
				case oci.FactKindTagObservation:
					tags = append(tags, fact.Payload["tag"].(string))
				case oci.FactKindIndex:
					indexes++
				case oci.FactKindReferrer:
					referrers++
				case oci.FactKindWarning:
					warnings++
				}
			}
			if !slices.Equal(tags, []string{"latest", "v2.0.0"}) {
				t.Fatalf("tag observations = %v, want [latest v2.0.0]", tags)
			}
			if indexes != 1 {
				t.Fatalf("image_index facts = %d, want 1", indexes)
			}
			if referrers != tc.wantRefs {
				t.Fatalf("referrer facts = %d, want %d", referrers, tc.wantRefs)
			}
			if warnings != tc.wantWarnings {
				t.Fatalf("warning facts = %d, want %d", warnings, tc.wantWarnings)
			}
		})
	}
}

func TestSourceNextDeduplicatesSharedDescriptorsAndWarnings(t *testing.T) {
	t.Parallel()

	m1Body := marshalJSON(t, map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageManifest,
		"config": map[string]any{
			"mediaType": "application/vnd.oci.image.config.v1+json",
			"digest":    dedupConfigDigest,
			"size":      256,
		},
		"layers": []map[string]any{
			{
				"mediaType":   "application/vnd.oci.image.layer.v1.tar+gzip",
				"digest":      dedupSharedLayer,
				"size":        1024,
				"annotations": map[string]string{"org.opencontainers.image.title": "base-v1"},
			},
			{
				"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
				"digest":    dedupEmptyLayer,
				"size":      32,
			},
			{
				"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
				"digest":    dedupEmptyLayer,
				"size":      32,
			},
		},
	})
	m2Body := marshalJSON(t, map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageManifest,
		"config": map[string]any{
			"mediaType": "application/vnd.oci.image.config.v1+json",
			"digest":    dedupConfigDigest,
			"size":      256,
		},
		"layers": []map[string]any{
			{
				"mediaType":   "application/vnd.docker.image.rootfs.diff.tar.gzip",
				"digest":      dedupSharedLayer,
				"size":        2048,
				"annotations": map[string]string{"org.opencontainers.image.title": "base-v2"},
			},
			{
				"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
				"digest":    dedupUniqueLayer,
				"size":      4096,
			},
		},
	})

	client := &dedupRegistryClient{
		tags: []string{"v1", "v2"},
		manifests: map[string]distribution.ManifestResponse{
			"v1": {
				Digest:    dedupManifestDigest1,
				MediaType: oci.MediaTypeOCIImageManifest,
				Body:      m1Body,
				SizeBytes: int64(len(m1Body)),
			},
			"v2": {
				Digest:    dedupManifestDigest2,
				MediaType: oci.MediaTypeOCIImageManifest,
				Body:      m2Body,
				SizeBytes: int64(len(m2Body)),
			},
		},
		blobErr: regfail.RegistryHTTPFailure("ecr", "", "get_blob", 404, nil),
	}
	source := newDedupSource("oci-dedup-descriptor-test", "team/shared-layers", client)
	collected, ok, err := source.Next(context.Background())
	if err != nil {
		t.Fatalf("Next() error = %v", err)
	}
	if !ok {
		t.Fatal("Next() ok = false, want true")
	}
	validateScanResult(t, collected, "oci-dedup-descriptor-test")

	var manifests, warnings int
	var descriptorDigests []string
	for _, fact := range collected.Facts {
		switch fact.Kind {
		case oci.FactKindManifest:
			manifests++
		case oci.FactKindDescriptor:
			descriptorDigests = append(descriptorDigests, fact.Payload["digest"].(string))
		case oci.FactKindWarning:
			warnings++
		}
	}
	if manifests != 2 {
		t.Fatalf("manifest facts = %d, want 2", manifests)
	}
	wantDigests := []string{dedupConfigDigest, dedupSharedLayer, dedupEmptyLayer, dedupUniqueLayer}
	if !slices.Equal(descriptorDigests, wantDigests) {
		t.Fatalf("descriptor digests = %v, want %v", descriptorDigests, wantDigests)
	}
	if warnings != 1 {
		t.Fatalf("warning facts = %d, want 1 deduplicated config_blob_unavailable warning", warnings)
	}
}
