// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	sdkconformance "github.com/eshu-hq/eshu-sdk/collector/conformance"
	"github.com/eshu-hq/eshu-sdk/factschema/fixturepack"
	"gopkg.in/yaml.v3"
)

// loadManifest reads the shipped component manifest for shape tests.
func loadManifest(t *testing.T) sdkconformance.Manifest {
	t.Helper()
	raw, err := os.ReadFile("manifest.yaml")
	if err != nil {
		t.Fatalf("os.ReadFile(manifest.yaml) error = %v", err)
	}
	var manifest sdkconformance.Manifest
	if err := yaml.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("yaml.Unmarshal(manifest.yaml) error = %v", err)
	}
	return manifest
}

var digestPattern = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)

// reducerConsumerPhase matches eshu-hq/eshu specs/fact-kind-registry.v1.yaml
// (families.oci_registry, reducer_domain: container_image_identity for all
// seven oci_registry.* kinds including oci_registry.warning; Refs eshu#13816).
const reducerConsumerPhase = "container_image_identity"

// TestDigestPatternRejectsMalformedImageRefs pins both sides of digestPattern:
// valid lowercase 64-hex digests match while uppercase, short, long, non-hex,
// and tag-only references fail.
func TestDigestPatternRejectsMalformedImageRefs(t *testing.T) {
	t.Parallel()

	const repo = "ghcr.io/eshu-hq/eshu-collector-oci-registry"
	valid := repo + "@sha256:" + strings.Repeat("a1", 32)
	if !digestPattern.MatchString(valid) {
		t.Fatalf("digestPattern rejected valid lowercase ref %q", valid)
	}
	for name, bad := range map[string]string{
		"uppercase hex": repo + "@sha256:" + strings.Repeat("A1", 32),
		"63 hex chars":  repo + "@sha256:" + strings.Repeat("a", 63),
		"65 hex chars":  repo + "@sha256:" + strings.Repeat("a", 65),
		"tag only":      repo + ":v0.4.1",
		"non-hex char":  repo + "@sha256:" + strings.Repeat("g", 64),
	} {
		if digestPattern.MatchString(bad) {
			t.Errorf("%s: digestPattern accepted malformed ref %q", name, bad)
		}
	}
}

// TestManifestReleaseProvenance proves the component manifest shape is valid:
// every artifact matches lowercase @sha256:<64-hex> syntax (pre-tag prep may
// carry the all-zero digest until the follow-up post-tag pin PR pins the
// published GHCR digest), every emitted fact family is versioned with declared
// confidence, and the reducer consumer contract names the core phase that
// materializes these facts.
func TestManifestReleaseProvenance(t *testing.T) {
	t.Parallel()

	manifest := loadManifest(t)
	if strings.TrimSpace(manifest.APIVersion) == "" || strings.TrimSpace(manifest.Kind) == "" {
		t.Fatal("manifest missing apiVersion/kind")
	}
	if strings.TrimSpace(manifest.Metadata.ID) == "" || strings.TrimSpace(manifest.Metadata.Version) == "" {
		t.Fatal("manifest missing metadata id/version")
	}
	if manifest.Metadata.ID != ComponentID {
		t.Fatalf("manifest id = %q, want %q", manifest.Metadata.ID, ComponentID)
	}
	if len(manifest.Spec.Artifacts) == 0 {
		t.Fatal("manifest declares no artifacts")
	}
	for _, artifact := range manifest.Spec.Artifacts {
		if !digestPattern.MatchString(artifact.Image) {
			t.Fatalf("artifact image %q is not digest-pinned with @sha256:[0-9a-f]{64}", artifact.Image)
		}
		if strings.HasSuffix(artifact.Image, "@sha256:"+strings.Repeat("0", 64)) {
			t.Fatalf("artifact image %q still carries the all-zero placeholder digest", artifact.Image)
		}
		if strings.Contains(artifact.Image, ":latest") {
			t.Fatalf("artifact image %q uses a mutable tag", artifact.Image)
		}
	}
	if len(manifest.Spec.EmittedFacts) == 0 {
		t.Fatal("manifest declares no emitted facts")
	}
	for _, family := range manifest.Spec.EmittedFacts {
		if strings.TrimSpace(family.Kind) == "" {
			t.Fatal("emitted fact kind empty")
		}
		if len(family.SchemaVersions) == 0 {
			t.Fatalf("fact kind %q has no schema versions", family.Kind)
		}
		if len(family.SourceConfidence) == 0 {
			t.Fatalf("fact kind %q has no source confidence", family.Kind)
		}
	}
	if got := manifest.Spec.ConsumerContracts.Reducer.Phases; !reflect.DeepEqual(got, []string{reducerConsumerPhase}) {
		t.Fatalf("consumerContracts.reducer.phases = %v, want [%s]", got, reducerConsumerPhase)
	}
	if strings.TrimSpace(manifest.Spec.Telemetry.MetricsPrefix) == "" {
		t.Fatal("manifest missing telemetry metrics prefix")
	}
}

// TestManifestDeclaresTheSevenOCIRegistryKindsWithPublishedSchemas keeps the
// manifest, the contract the handler emits against, and the published payload
// schemas in step: every kind is declared once at schema 1.0.0 with reported
// confidence and a payloadSchemaRef that resolves in the pinned fixture pack.
func TestManifestDeclaresTheSevenOCIRegistryKindsWithPublishedSchemas(t *testing.T) {
	t.Parallel()

	manifest := loadManifest(t)
	want := FactKinds()
	var got []string
	for _, family := range manifest.Spec.EmittedFacts {
		got = append(got, family.Kind)
		if strings.Join(family.SchemaVersions, ",") != SchemaVersion || strings.Join(family.SourceConfidence, ",") != "reported" {
			t.Errorf("%s: schemaVersions=%v sourceConfidence=%v", family.Kind, family.SchemaVersions, family.SourceConfidence)
		}
		if family.PayloadSchemaRef != family.Kind {
			t.Errorf("%s: payloadSchemaRef = %q, want the kind", family.Kind, family.PayloadSchemaRef)
		}
		if _, ok := fixturepack.SchemaFor(family.PayloadSchemaRef); !ok {
			t.Errorf("%s: pinned fixture pack has no schema %q", family.Kind, family.PayloadSchemaRef)
		}
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("manifest kinds %v, FactKinds() %v", got, want)
	}
	if len(manifest.Spec.CollectorKinds) != 1 || manifest.Spec.CollectorKinds[0] != CollectorKind {
		t.Fatalf("collectorKinds = %v, want [%s]", manifest.Spec.CollectorKinds, CollectorKind)
	}
	contract := manifest.Contract()
	if !reflect.DeepEqual(contract, Contract()) {
		t.Fatalf("manifest contract differs from Contract():\n%+v\n%+v", contract, Contract())
	}
}
