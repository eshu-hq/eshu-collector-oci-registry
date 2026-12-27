// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/scopecursor"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

// cursorClient is a multi-tag registry stub: every tag has its own manifest
// digest and every subject digest its own referrer list, so a test can add,
// delete, repoint, or attest a tag without touching the others.
type cursorClient struct {
	tags         map[string]string // tag -> manifest digest
	referrers    map[string][]oci.Descriptor
	incomplete   bool
	referrersErr error
	blobErr      error
	pingErr      error
}

func cursorDigest(c byte) string { return "sha256:" + strings.Repeat(string(c), 64) }

func newCursorClient() *cursorClient {
	return &cursorClient{
		tags:      map[string]string{"latest": cursorDigest('a'), "v1": cursorDigest('d')},
		referrers: map[string][]oci.Descriptor{},
	}
}

func (c *cursorClient) clone() *cursorClient {
	next := *c
	next.tags = make(map[string]string, len(c.tags))
	for tag, digest := range c.tags {
		next.tags[tag] = digest
	}
	next.referrers = make(map[string][]oci.Descriptor, len(c.referrers))
	for digest, list := range c.referrers {
		next.referrers[digest] = slices.Clone(list)
	}
	return &next
}

func (c *cursorClient) Ping(context.Context) error { return c.pingErr }

func (c *cursorClient) ListTags(context.Context, string, int) (distribution.TagListResponse, error) {
	tags := make([]string, 0, len(c.tags))
	for tag := range c.tags {
		tags = append(tags, tag)
	}
	slices.Sort(tags)
	return distribution.TagListResponse{Tags: tags, Complete: !c.incomplete}, nil
}

func (c *cursorClient) GetManifest(_ context.Context, _, reference string) (distribution.ManifestResponse, error) {
	digest, ok := c.tags[reference]
	if !ok {
		digest = reference
	}
	body, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageManifest,
		"config": map[string]any{
			"mediaType": "application/vnd.oci.image.config.v1+json",
			"digest":    parityConfigDigest,
			"size":      256,
		},
		"layers": []map[string]any{{
			"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
			"digest":    parityLayerDigest,
			"size":      1024,
		}},
	})
	if err != nil {
		return distribution.ManifestResponse{}, err
	}
	return distribution.ManifestResponse{
		Digest: digest, MediaType: oci.MediaTypeOCIImageManifest, Body: body, SizeBytes: int64(len(body)),
	}, nil
}

func (c *cursorClient) GetBlob(context.Context, string, string) (distribution.BlobResponse, error) {
	if c.blobErr != nil {
		return distribution.BlobResponse{}, c.blobErr
	}
	return distribution.BlobResponse{}, nil
}

func (c *cursorClient) ListReferrers(_ context.Context, _, subject string) (distribution.ReferrersResponse, error) {
	if c.referrersErr != nil {
		return distribution.ReferrersResponse{}, c.referrersErr
	}
	return distribution.ReferrersResponse{Referrers: slices.Clone(c.referrers[subject])}, nil
}

func referrerOf(c byte) oci.Descriptor {
	return oci.Descriptor{
		Digest: cursorDigest(c), MediaType: oci.MediaTypeOCIImageManifest, SizeBytes: 128,
		ArtifactType: "application/vnd.in-toto+json",
	}
}

// cursorRun is one HandleWithCursor call with its captured stderr.
type cursorRun struct {
	result sdk.Result
	update *scopecursor.Update
	log    string
}

// runCursor serves one claim against client at clock now. config is the
// activation config, which may carry a host_scope_cursor key.
func runCursor(t *testing.T, client runtime.RegistryClient, config map[string]any, now time.Time) cursorRun {
	t.Helper()
	var log bytes.Buffer
	handler := Handler{
		Now: func() time.Time { return now },
		NewClient: runtime.ClientFactoryFunc(func(context.Context, runtime.TargetConfig) (runtime.RegistryClient, error) {
			return client, nil
		}),
		Log: &log,
	}
	claim := handlerClaim()
	claim.Deadline = now.Add(time.Hour)
	result, update, err := handler.HandleWithCursor(context.Background(), Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           claim,
		Contract:        Contract(),
		Config:          config,
	})
	if err != nil {
		t.Fatalf("HandleWithCursor() error = %v, want none", err)
	}
	return cursorRun{result: result, update: update, log: log.String()}
}

// hostCursorFor renders an emitted update as the host_scope_cursor value the
// host injects on the next claim.
func hostCursorFor(update *scopecursor.Update) map[string]any {
	cursor := map[string]any{
		"cursor_value": update.CursorValue,
		"cas_version":  1,
		"updated_at":   "2026-10-01T12:00:00Z",
	}
	if len(update.Metadata) > 0 {
		metadata := make(map[string]any, len(update.Metadata))
		for key, value := range update.Metadata {
			metadata[key] = value
		}
		cursor["metadata"] = metadata
	}
	return cursor
}

// simulateHostCursorUpdate applies one satellite cursor update to the host's
// stored cursor the way core Eshu does: nil or hold=true leaves the stored
// cursor untouched; hold=false overwrites it with the emitted update.
func simulateHostCursorUpdate(stored, update *scopecursor.Update) *scopecursor.Update {
	if update == nil || update.Hold {
		return stored
	}
	return update
}

// configWithCursor is the target config plus an injected host cursor.
func configWithCursor(update *scopecursor.Update) map[string]any {
	config := handlerTargetConfig()
	if update != nil {
		config[scopecursor.HostConfigKey] = hostCursorFor(update)
	}
	return config
}

func decisionTokens(log string) []string {
	var tokens []string
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		var record struct {
			Event    string `json:"event"`
			Decision string `json:"cursor_decision"`
			Reason   string `json:"reason"`
		}
		if json.Unmarshal([]byte(line), &record) != nil || record.Event != "scope_cursor" {
			continue
		}
		token := record.Decision
		if record.Reason != "" {
			token += ":" + record.Reason
		}
		tokens = append(tokens, token)
	}
	return tokens
}

func requireDecisions(t *testing.T, log string, want ...string) {
	t.Helper()
	if got := decisionTokens(log); !slices.Equal(got, want) {
		t.Fatalf("cursor decisions = %v, want %v (log %q)", got, want, log)
	}
}

// advanceCursor runs a first claim and returns its (full) run, requiring a
// clean advance so tests can chain a second claim from the stored cursor.
func advanceCursor(t *testing.T, client runtime.RegistryClient, now time.Time) cursorRun {
	t.Helper()
	first := runCursor(t, client, handlerTargetConfig(), now)
	if first.result.State != sdk.ResultComplete || len(first.result.Facts) == 0 {
		t.Fatalf("first claim state=%q facts=%d, want a full complete", first.result.State, len(first.result.Facts))
	}
	if first.update == nil || first.update.Hold {
		t.Fatalf("first claim cursor = %+v, want an advance", first.update)
	}
	return first
}

// isUnconfirmedSentinel reports whether update is exactly
// {"cursor_value": "oci-registry-unconfirmed"} with hold=false and all other
// cursor fields empty.
func isUnconfirmedSentinel(update *scopecursor.Update) bool {
	return update != nil && !update.Hold && update.CursorValue == cursorUnconfirmedSentinel &&
		update.ETag == "" && update.Serial == "" && update.WatermarkAt == "" && len(update.Metadata) == 0
}
