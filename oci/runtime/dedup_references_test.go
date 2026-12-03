// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

type countingManifestClient struct {
	*dedupRegistryClient
	rawTags       []string
	manifestCalls int
}

func (c *countingManifestClient) ListTags(context.Context, string, int) (distribution.TagListResponse, error) {
	return distribution.TagListResponse{Tags: c.rawTags, Complete: true}, nil
}

func (c *countingManifestClient) GetManifest(ctx context.Context, repo, ref string) (distribution.ManifestResponse, error) {
	c.manifestCalls++
	return c.dedupRegistryClient.GetManifest(ctx, repo, ref)
}

func TestSourceNextDeduplicatesConfiguredAndListedReferences(t *testing.T) {
	t.Parallel()

	const (
		digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		cfgDig  = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	)

	newClient := func(listedTags []string) *countingManifestClient {
		return &countingManifestClient{
			rawTags: listedTags,
			dedupRegistryClient: &dedupRegistryClient{
				manifests: map[string]distribution.ManifestResponse{
					"latest": {
						MediaType: oci.MediaTypeOCIImageManifest,
						Digest:    digestA,
						SizeBytes: 128,
						Body:      []byte(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"` + cfgDig + `","size":32},"layers":[]}`),
					},
					"v1.0.0": {
						MediaType: oci.MediaTypeOCIImageManifest,
						Digest:    digestB,
						SizeBytes: 128,
						Body:      []byte(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"` + cfgDig + `","size":32},"layers":[]}`),
					},
				},
				blobs: map[string]distribution.BlobResponse{
					cfgDig: {Body: []byte(`{"config":{"Labels":{}}}`)},
				},
				referrers: map[string]distribution.ReferrersResponse{},
			},
		}
	}

	now := time.Date(2026, time.December, 3, 20, 0, 0, 0, time.UTC)

	t.Run("duplicate configured references preserve order and emit zero duplicates", func(t *testing.T) {
		t.Parallel()

		dupClient := newClient(nil)
		dupSource := &Source{
			Config: Config{
				CollectorInstanceID: "oci-test",
				Targets: []TargetConfig{{
					Provider:   oci.ProviderECR,
					Registry:   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
					Repository: "team/refs",
					Region:     "us-east-1",
					SourceURI:  "oci://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/refs",
					References: []string{"latest", " latest ", "", "v1.0.0", "latest"},
				}},
			},
			ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) { return dupClient, nil }),
			Clock:         func() time.Time { return now },
		}
		dupRes, ok, err := dupSource.Next(context.Background())
		if err != nil || !ok {
			t.Fatalf("dup Next() = (%v, %v), want (true, nil)", ok, err)
		}
		validateScanResult(t, dupRes, "oci-test")
		if dupClient.manifestCalls != 2 {
			t.Fatalf("manifestCalls = %d, want 2", dupClient.manifestCalls)
		}

		cleanClient := newClient(nil)
		cleanSource := &Source{
			Config: Config{
				CollectorInstanceID: "oci-test",
				Targets: []TargetConfig{{
					Provider:   oci.ProviderECR,
					Registry:   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
					Repository: "team/refs",
					Region:     "us-east-1",
					SourceURI:  "oci://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/refs",
					References: []string{"latest", "v1.0.0"},
				}},
			},
			ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) { return cleanClient, nil }),
			Clock:         func() time.Time { return now },
		}
		cleanRes, ok, err := cleanSource.Next(context.Background())
		if err != nil || !ok {
			t.Fatalf("clean Next() = (%v, %v), want (true, nil)", ok, err)
		}
		if dupRes.Generation.FreshnessHint != cleanRes.Generation.FreshnessHint {
			t.Fatalf("FreshnessHint = %q, want %q", dupRes.Generation.FreshnessHint, cleanRes.Generation.FreshnessHint)
		}
	})

	t.Run("whitespace-padded duplicate listed tags deduplicate without mutating response", func(t *testing.T) {
		t.Parallel()

		rawTags := []string{"v1.0.0", " latest ", "", "latest"}
		origCopy := slices.Clone(rawTags)
		client := newClient(rawTags)
		source := &Source{
			Config: Config{
				CollectorInstanceID: "oci-test",
				Targets: []TargetConfig{{
					Provider:   oci.ProviderECR,
					Registry:   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
					Repository: "team/listed",
					Region:     "us-east-1",
					SourceURI:  "oci://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/listed",
					TagLimit:   10,
				}},
			},
			ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) { return client, nil }),
			Clock:         func() time.Time { return now },
		}
		res, ok, err := source.Next(context.Background())
		if err != nil || !ok {
			t.Fatalf("Next() = (%v, %v), want (true, nil)", ok, err)
		}
		validateScanResult(t, res, "oci-test")
		if client.manifestCalls != 2 {
			t.Fatalf("manifestCalls = %d, want 2", client.manifestCalls)
		}
		if !slices.Equal(rawTags, origCopy) {
			t.Fatalf("response.Tags mutated: got %v, want %v", rawTags, origCopy)
		}
	})
}
