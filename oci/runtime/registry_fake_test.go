// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

// mapRegistryClient is a RegistryClient whose manifests, blobs, and referrers
// are keyed by reference or digest, and which records every call.
type mapRegistryClient struct {
	mu           sync.Mutex
	tags         []string
	manifests    map[string]distribution.ManifestResponse
	manifestErrs map[string]error
	blobs        map[string][]byte
	referrers    map[string]distribution.ReferrersResponse
	referrerErr  error
	calls        []string
}

func newMapRegistryClient() *mapRegistryClient {
	return &mapRegistryClient{
		manifests:    map[string]distribution.ManifestResponse{},
		manifestErrs: map[string]error{},
		blobs:        map[string][]byte{},
		referrers:    map[string]distribution.ReferrersResponse{},
	}
}

func (c *mapRegistryClient) record(call string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call)
}

func (c *mapRegistryClient) callCount(call string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, recorded := range c.calls {
		if recorded == call {
			count++
		}
	}
	return count
}

func (c *mapRegistryClient) Ping(context.Context) error { return nil }

func (c *mapRegistryClient) ListTags(context.Context, string, int) (distribution.TagListResponse, error) {
	return distribution.TagListResponse{Tags: append([]string(nil), c.tags...), Complete: true}, nil
}

func (c *mapRegistryClient) GetManifest(_ context.Context, _, reference string) (distribution.ManifestResponse, error) {
	c.record("manifest:" + reference)
	if err := c.manifestErrs[reference]; err != nil {
		return distribution.ManifestResponse{}, err
	}
	manifest, ok := c.manifests[reference]
	if !ok {
		return distribution.ManifestResponse{}, fmt.Errorf("fake registry has no manifest %q", reference)
	}
	return manifest, nil
}

func (c *mapRegistryClient) GetBlob(_ context.Context, _, digest string) (distribution.BlobResponse, error) {
	c.record("blob:" + digest)
	body, ok := c.blobs[digest]
	if !ok {
		return distribution.BlobResponse{}, fmt.Errorf("fake registry has no blob %q", digest)
	}
	return distribution.BlobResponse{Body: body, Digest: digest, SizeBytes: int64(len(body))}, nil
}

func (c *mapRegistryClient) ListReferrers(_ context.Context, _, digest string) (distribution.ReferrersResponse, error) {
	c.record("referrers:" + digest)
	if c.referrerErr != nil {
		return distribution.ReferrersResponse{}, c.referrerErr
	}
	return c.referrers[digest], nil
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return body
}

func contentDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// addManifest stores body under its content digest (and under tag, if set)
// and returns the digest.
func (c *mapRegistryClient) addManifest(t *testing.T, tag, mediaType string, body any) string {
	t.Helper()
	raw := mustJSON(t, body)
	digest := contentDigest(raw)
	response := distribution.ManifestResponse{Body: raw, Digest: digest, MediaType: mediaType, SizeBytes: int64(len(raw))}
	c.manifests[digest] = response
	if tag != "" {
		c.manifests[tag] = response
	}
	return digest
}

// addImage stores an image config blob and an image manifest that points at
// it, returning the manifest digest and the config digest.
func (c *mapRegistryClient) addImage(t *testing.T, tag string, config map[string]any, annotations map[string]string) (string, string) {
	t.Helper()
	configBody := mustJSON(t, config)
	configDigest := contentDigest(configBody)
	c.blobs[configDigest] = configBody
	manifest := map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageManifest,
		"config":        map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": configDigest, "size": len(configBody)},
		"layers":        []any{map[string]any{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": contentDigest([]byte(tag + configDigest)), "size": 100}},
	}
	if len(annotations) > 0 {
		manifest["annotations"] = annotations
	}
	return c.addManifest(t, tag, oci.MediaTypeOCIImageManifest, manifest), configDigest
}

func runtimeTestSource(client RegistryClient, references ...string) Source {
	target := TargetConfig{
		Provider:     oci.ProviderGHCR,
		Registry:     "ghcr.io",
		Repository:   "team/api",
		TagLimit:     10,
		FencingToken: 3,
	}
	if len(references) > 0 {
		target.References = references
	}
	return Source{
		Config: Config{CollectorInstanceID: "oci-multiarch-test", Targets: []TargetConfig{target}},
		ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) {
			return client, nil
		}),
		Clock: func() time.Time { return time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC) },
	}
}

func factsOfKind(facts []sdk.Fact, kind string) []sdk.Fact {
	var matched []sdk.Fact
	for _, fact := range facts {
		if fact.Kind == kind {
			matched = append(matched, fact)
		}
	}
	return matched
}

func factByDigest(t *testing.T, facts []sdk.Fact, kind, digest string) sdk.Fact {
	t.Helper()
	for _, fact := range factsOfKind(facts, kind) {
		if fact.Payload["digest"] == digest {
			return fact
		}
	}
	t.Fatalf("no %s fact for digest %s", kind, digest)
	return sdk.Fact{}
}

func assertUniqueStableKeys(t *testing.T, facts []sdk.Fact) {
	t.Helper()
	seen := map[string]string{}
	for _, fact := range facts {
		key := fact.Kind + "|" + fact.StableKey
		if _, dup := seen[key]; dup {
			t.Fatalf("duplicate fact %s", key)
		}
		seen[key] = fact.Kind
	}
}
