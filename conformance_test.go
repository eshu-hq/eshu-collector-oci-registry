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
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
	sdkconformance "github.com/eshu-hq/eshu-sdk/collector/conformance"
	"github.com/eshu-hq/eshu-sdk/factschema/fixturepack"
)

func conformanceDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// startConformanceRegistry serves a deterministic local OCI Distribution HTTP
// surface covering tags, a multi-arch image index with a content-addressed
// child manifest, an OCI image config blob, a referrer index, and a second tag
// that omits Docker-Content-Digest to exercise oci_registry.warning emission.
func startConformanceRegistry(t *testing.T, repoKey, repository string) *httptest.Server {
	t.Helper()

	configBody := []byte(`{
		"architecture": "amd64",
		"os": "linux",
		"created": "2026-06-19T00:00:00Z",
		"config": {
			"Labels": {
				"org.opencontainers.image.source": "https://github.com/example/app",
				"org.opencontainers.image.revision": "0123456789abcdef0123456789abcdef01234567"
			}
		}
	}`)
	configDigest := conformanceDigest(configBody)
	layerDigest := "sha256:" + strings.Repeat("b", 64)

	childManifestBody, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageManifest,
		"config": map[string]any{
			"mediaType": "application/vnd.oci.image.config.v1+json",
			"digest":    configDigest,
			"size":      len(configBody),
		},
		"layers": []map[string]any{{
			"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
			"digest":    layerDigest,
			"size":      1024,
		}},
		"annotations": map[string]string{
			"org.opencontainers.image.version": "1.0.0",
		},
	})
	if err != nil {
		t.Fatalf("marshal child manifest: %v", err)
	}
	childManifestDigest := conformanceDigest(childManifestBody)

	computedManifestBody, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageManifest,
		"config": map[string]any{
			"mediaType": "application/vnd.oci.image.config.v1+json",
			"digest":    configDigest,
			"size":      len(configBody),
		},
		"layers": []map[string]any{{
			"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
			"digest":    layerDigest,
			"size":      1024,
		}},
		"annotations": map[string]string{
			"org.opencontainers.image.version": "1.0.1",
		},
	})
	if err != nil {
		t.Fatalf("marshal computed manifest: %v", err)
	}

	indexBody, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageIndex,
		"manifests": []map[string]any{{
			"mediaType": oci.MediaTypeOCIImageManifest,
			"digest":    childManifestDigest,
			"size":      len(childManifestBody),
			"platform": map[string]any{
				"os":           "linux",
				"architecture": "amd64",
			},
		}},
		"annotations": map[string]string{
			"org.opencontainers.image.source": "https://github.com/example/app",
		},
	})
	if err != nil {
		t.Fatalf("marshal image index: %v", err)
	}
	indexDigest := conformanceDigest(indexBody)

	referrerDigest := "sha256:" + strings.Repeat("c", 64)
	referrersBody, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     oci.MediaTypeOCIImageIndex,
		"manifests": []map[string]any{{
			"mediaType":    oci.MediaTypeOCIImageManifest,
			"digest":       referrerDigest,
			"size":         256,
			"artifactType": "application/vnd.in-toto+json",
		}},
	})
	if err != nil {
		t.Fatalf("marshal referrers index: %v", err)
	}

	prefix := "/artifactory/api/docker/" + repoKey + "/v2"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case prefix + "/":
			w.WriteHeader(http.StatusOK)
		case prefix + "/" + repository + "/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"` + repository + `","tags":["v1-index","v1-computed"]}`))
		case prefix + "/" + repository + "/manifests/v1-index":
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
			w.Header().Set("Docker-Content-Digest", indexDigest)
			_, _ = w.Write(indexBody)
		case prefix + "/" + repository + "/manifests/" + childManifestDigest:
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
			w.Header().Set("Docker-Content-Digest", childManifestDigest)
			_, _ = w.Write(childManifestBody)
		case prefix + "/" + repository + "/manifests/v1-computed":
			// Intentionally omit Docker-Content-Digest so runtime computes the
			// digest locally and emits an oci_registry.warning fact.
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
			_, _ = w.Write(computedManifestBody)
		case prefix + "/" + repository + "/blobs/" + configDigest:
			w.Header().Set("Content-Type", "application/vnd.oci.image.config.v1+json")
			_, _ = w.Write(configBody)
		case prefix + "/" + repository + "/referrers/" + indexDigest:
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
			_, _ = w.Write(referrersBody)
		default:
			if strings.HasPrefix(r.URL.Path, prefix+"/"+repository+"/referrers/") {
				w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
				_, _ = w.Write([]byte(`{"schemaVersion":2,"mediaType":"` + oci.MediaTypeOCIImageIndex + `","manifests":[]}`))
				return
			}
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func conformancePayloadSchemas(t *testing.T, manifest sdkconformance.Manifest) map[string]json.RawMessage {
	t.Helper()
	schemas := make(map[string]json.RawMessage, len(manifest.Spec.EmittedFacts))
	for _, family := range manifest.Spec.EmittedFacts {
		schema, ok := fixturepack.SchemaFor(family.PayloadSchemaRef)
		if !ok {
			t.Fatalf("fixturepack has no schema for %q", family.PayloadSchemaRef)
		}
		schemas[family.Kind] = schema
	}
	return schemas
}

func cloneSDKResult(t *testing.T, src sdk.Result) sdk.Result {
	t.Helper()
	raw, err := json.Marshal(src)
	if err != nil {
		t.Fatalf("marshal result for clone: %v", err)
	}
	var cloned sdk.Result
	if err := json.Unmarshal(raw, &cloned); err != nil {
		t.Fatalf("unmarshal cloned result: %v", err)
	}
	return cloned
}

func hasFindingCode(report sdkconformance.Report, want sdkconformance.FindingCode) bool {
	for _, finding := range report.Findings {
		if finding.Code == want {
			return true
		}
	}
	return false
}

// ociCoreFacts authorizes the seven core-owned oci_registry kinds against
// container_image_identity, matching eshu-hq/eshu specs/fact-kind-registry.v1.yaml
// (families.oci_registry covers all seven kinds including oci_registry.warning).
func ociCoreFacts(manifest sdkconformance.Manifest) *sdkconformance.CoreFactContext {
	facts := make([]sdkconformance.CoreFactAuthorization, 0, len(FactKinds()))
	for _, kind := range FactKinds() {
		facts = append(facts, sdkconformance.CoreFactAuthorization{
			Kind: kind,
			Emissions: []sdkconformance.CoreFactEmission{{
				CollectorKind:  CollectorKind,
				SchemaVersions: []string{SchemaVersion},
			}},
			ReducerPhases:    []string{reducerConsumerPhase},
			PayloadSchemaRef: kind,
		})
	}
	return &sdkconformance.CoreFactContext{
		ComponentID:      manifest.Metadata.ID,
		ComponentVersion: manifest.Metadata.Version,
		Facts:            facts,
	}
}

// TestEndToEndConformanceValidatesAllSevenFactKinds runs Handler.Handle against
// a deterministic local OCI Distribution HTTP server via the real provider
// factory, verifies all seven declared oci_registry.* fact kinds are emitted,
// and proves conformance.Run(ModeFixture) validates both the manifest and
// every emitted fact payload against the pinned fixturepack schemas.
func TestEndToEndConformanceValidatesAllSevenFactKinds(t *testing.T) {
	t.Parallel()

	const (
		repoKey    = "docker-local"
		repository = "team/app"
	)
	server := startConformanceRegistry(t, repoKey, repository)
	observedAt := time.Date(2026, 6, 19, 12, 0, 0, 0, time.UTC)

	distBase := server.URL + "/artifactory/api/docker/" + repoKey
	scopeID := "oci-registry://" + oci.NormalizeRegistry(distBase) + "/" + repository
	claim := sdk.Claim{
		ComponentID:   ComponentID,
		InstanceID:    "oci-conformance-test",
		CollectorKind: CollectorKind,
		SourceSystem:  SourceSystem,
		Scope:         sdk.Scope{ID: scopeID, Kind: "container_registry_repository"},
		SourceRunID:   "run-conformance-1",
		GenerationID:  "generation-conformance-1",
		WorkItemID:    "work-conformance-1",
		FencingToken:  "11",
		Attempt:       1,
		Deadline:      observedAt.Add(time.Hour),
		ConfigHandle:  "component-config:oci-registry-conformance",
	}
	targetConfig := map[string]any{
		"provider":       "jfrog",
		"base_url":       server.URL,
		"repository_key": repoKey,
		"repository":     repository,
		"tag_limit":      10,
		"visibility":     "private",
		"auth_mode":      "anonymous",
		"source_uri":     distBase + "/v2/" + repository,
	}

	handler := Handler{
		Now: func() time.Time { return observedAt },
	}
	result, err := handler.Handle(context.Background(), Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           claim,
		Contract:        Contract(),
		Config:          targetConfig,
	})
	if err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	if result.State != sdk.ResultComplete {
		t.Fatalf("State = %q, want %q (statuses=%+v)", result.State, sdk.ResultComplete, result.Statuses)
	}

	emittedKinds := make(map[string]int, len(FactKinds()))
	for _, fact := range result.Facts {
		emittedKinds[fact.Kind]++
	}
	for _, kind := range FactKinds() {
		if emittedKinds[kind] == 0 {
			t.Fatalf("expected emitted fact kind %q to be present; got counts=%v", kind, emittedKinds)
		}
	}

	manifest := loadManifest(t)
	schemas := conformancePayloadSchemas(t, manifest)

	coreFacts := ociCoreFacts(manifest)
	reserved := FactKinds()
	report := sdkconformance.Run(sdkconformance.Request{
		Manifest:          manifest,
		Fixtures:          []sdk.Result{result},
		Mode:              sdkconformance.ModeFixture,
		PayloadSchemas:    schemas,
		CoreFacts:         coreFacts,
		ReservedFactKinds: reserved,
	})
	if !report.OK() {
		t.Fatalf("conformance.Run(ModeFixture) failed: status=%q findings=%+v", report.Status, report.Findings)
	}
	if !report.Summary.IdempotentReemissionChecked {
		t.Fatal("conformance report did not check idempotent re-emission")
	}
	if report.Summary.FactCount != len(result.Facts) {
		t.Fatalf("conformance FactCount = %d, want %d", report.Summary.FactCount, len(result.Facts))
	}

	t.Run("reserved core kinds fail closed without CoreFacts and pass with trusted CoreFacts", func(t *testing.T) {
		t.Parallel()

		unauthed := sdkconformance.Run(sdkconformance.Request{
			Manifest:          manifest,
			Fixtures:          []sdk.Result{result},
			Mode:              sdkconformance.ModeFixture,
			ReservedFactKinds: reserved,
			PayloadSchemas:    schemas,
		})
		if unauthed.OK() || !hasFindingCode(unauthed, sdkconformance.FindingManifestInvalid) {
			t.Fatalf("reserved kinds without CoreFacts: status=%q findings=%+v, want %q",
				unauthed.Status, unauthed.Findings, sdkconformance.FindingManifestInvalid)
		}

		authed := sdkconformance.Run(sdkconformance.Request{
			Manifest:          manifest,
			Fixtures:          []sdk.Result{result},
			Mode:              sdkconformance.ModeFixture,
			ReservedFactKinds: reserved,
			PayloadSchemas:    schemas,
			CoreFacts:         coreFacts,
		})
		if !authed.OK() {
			t.Fatalf("conformance.Run with trusted CoreFacts failed: status=%q findings=%+v",
				authed.Status, authed.Findings)
		}
	})

	t.Run("negative schema proof rejects mutated required field", func(t *testing.T) {
		t.Parallel()

		bad := cloneSDKResult(t, result)
		mutated := false
		for i := range bad.Facts {
			if bad.Facts[i].Kind == FactKindManifest {
				bad.Facts[i].Payload["digest"] = 12345
				mutated = true
				break
			}
		}
		if !mutated {
			t.Fatal("could not locate oci_registry.image_manifest fact to mutate")
		}
		negReport := sdkconformance.Run(sdkconformance.Request{
			Manifest:          manifest,
			Fixtures:          []sdk.Result{bad},
			Mode:              sdkconformance.ModeFixture,
			PayloadSchemas:    schemas,
			CoreFacts:         coreFacts,
			ReservedFactKinds: reserved,
		})
		if negReport.OK() || !hasFindingCode(negReport, sdkconformance.FindingPayloadSchemaInvalid) {
			t.Fatalf("mutated payload report: status=%q findings=%+v, want %q",
				negReport.Status, negReport.Findings, sdkconformance.FindingPayloadSchemaInvalid)
		}
	})

	t.Run("negative protocol proof rejects unsupported protocol version", func(t *testing.T) {
		t.Parallel()

		badProto := cloneSDKResult(t, result)
		badProto.ProtocolVersion = "collector-sdk/v999alpha1"
		protoReport := sdkconformance.Run(sdkconformance.Request{
			Manifest:          manifest,
			Fixtures:          []sdk.Result{badProto},
			Mode:              sdkconformance.ModeFixture,
			PayloadSchemas:    schemas,
			CoreFacts:         coreFacts,
			ReservedFactKinds: reserved,
		})
		if protoReport.OK() || !hasFindingCode(protoReport, sdkconformance.FindingFixtureContractFailed) {
			t.Fatalf("unsupported protocol report: status=%q findings=%+v, want %q",
				protoReport.Status, protoReport.Findings, sdkconformance.FindingFixtureContractFailed)
		}
		if _, err := ParseRequest(strings.NewReader(`{"protocol_version":"collector-sdk/v999alpha1"}`)); err == nil {
			t.Fatal("ParseRequest accepted unsupported protocol_version")
		}
	})
}
