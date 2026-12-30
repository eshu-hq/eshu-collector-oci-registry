// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package oci

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	sdk "github.com/eshu-hq/eshu-sdk/collector"
	"github.com/eshu-hq/eshu-sdk/factschema"
	ociregistryv1 "github.com/eshu-hq/eshu-sdk/factschema/ociregistry/v1"
)

const (
	provenanceIndexDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	provenanceChildDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	provenanceConfig      = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	provenanceSubject     = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	provenanceBaseDigest  = "sha256:5555555555555555555555555555555555555555555555555555555555555555"
)

func provenanceRepository() RepositoryIdentity {
	return RepositoryIdentity{Provider: ProviderGHCR, Registry: "ghcr.io", Repository: "team/api"}
}

func TestKnownAnnotationAllowlistCoversProvenanceKeys(t *testing.T) {
	t.Parallel()

	for _, key := range ociregistryv1.ProvenanceAnnotationKeys {
		if !knownAnnotation(key) {
			t.Errorf("knownAnnotation(%q) = false, want true", key)
		}
	}
	if knownAnnotation("com.example.internal.secret") {
		t.Fatal("non-allowlisted annotation is known")
	}
}

func TestResolveImageProvenancePrefersAnnotationsAndSanitizes(t *testing.T) {
	t.Parallel()

	got := ResolveImageProvenance(
		map[string]string{
			ociregistryv1.AnnotationSource:   "https://user:pass@github.com/team/api?token=abc",
			ociregistryv1.AnnotationBaseName: "docker.io/library/alpine:3.20",
			"com.example.private":            "hidden",
		},
		map[string]string{
			ociregistryv1.AnnotationSource:     "https://github.com/other/repo",
			ociregistryv1.AnnotationRevision:   "abc123",
			ociregistryv1.AnnotationBaseDigest: provenanceBaseDigest,
			ociregistryv1.AnnotationLicenses:   "Apache-2.0",
			ociregistryv1.AnnotationVendor:     "Example",
			ociregistryv1.AnnotationCreated:    "2026-12-01T00:00:00Z",
		},
	)
	want := ImageProvenance{
		Created:          "2026-12-01T00:00:00Z",
		Licenses:         "Apache-2.0",
		Vendor:           "Example",
		BaseImageName:    "docker.io/library/alpine:3.20",
		BaseImageDigest:  provenanceBaseDigest,
		SourceRepository: "https://github.com/team/api",
		SourceRevision:   "abc123",
	}
	if got != want {
		t.Fatalf("ResolveImageProvenance() = %+v, want %+v", got, want)
	}
}

func TestManifestEnvelopeCarriesTypedProvenanceAndPlatform(t *testing.T) {
	t.Parallel()

	fact, err := NewManifestEnvelope(ManifestObservation{
		Repository: provenanceRepository(),
		Descriptor: Descriptor{
			Digest:       provenanceChildDigest,
			MediaType:    MediaTypeOCIImageManifest,
			SizeBytes:    700,
			ArtifactType: "application/vnd.example.thing",
			Platform:     Platform{OS: "linux", Architecture: "arm64", Variant: "v8"},
		},
		Annotations: map[string]string{
			ociregistryv1.AnnotationSource:   "https://github.com/team/api",
			ociregistryv1.AnnotationBaseName: "docker.io/library/alpine:3.20",
			"com.example.internal":           "do-not-leak",
		},
		Subject: &Descriptor{Digest: provenanceSubject, MediaType: MediaTypeOCIImageManifest, SizeBytes: 10},
		Config:  Descriptor{Digest: provenanceConfig, MediaType: "application/vnd.oci.image.config.v1+json", SizeBytes: 100},
		ConfigLabels: map[string]string{
			ociregistryv1.AnnotationRevision: "abc123",
			"com.example.build-secret":       "do-not-leak",
		},
		ImageConfig:         ImageConfig{OS: "linux", Architecture: "arm64", Variant: "v8", Created: "2026-12-02T03:04:05Z"},
		GenerationID:        "generation-1",
		CollectorInstanceID: "collector-1",
		ObservedAt:          time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("NewManifestEnvelope() error = %v", err)
	}
	payload := fact.Payload
	for key, want := range map[string]string{
		"os":                "linux",
		"architecture":      "arm64",
		"variant":           "v8",
		"created":           "2026-12-02T03:04:05Z",
		"source_repository": "https://github.com/team/api",
		"source_revision":   "abc123",
		"base_image_name":   "docker.io/library/alpine:3.20",
		"artifact_type":     "application/vnd.example.thing",
	} {
		if got := payload[key]; got != want {
			t.Errorf("payload[%q] = %#v, want %q", key, got, want)
		}
	}
	for _, absent := range []string{"licenses", "vendor", "base_image_digest"} {
		if _, ok := payload[absent]; ok {
			t.Errorf("payload[%q] present, want omitted when unobserved", absent)
		}
	}
	annotations, _ := payload["annotations"].(map[string]string)
	if annotations["com.example.internal"] != RedactedValue || annotations[ociregistryv1.AnnotationSource] != "https://github.com/team/api" {
		t.Fatalf("annotations = %#v, want allowlisted kept and others redacted", annotations)
	}
	labels, _ := payload["config_labels"].(map[string]string)
	if labels["com.example.build-secret"] != RedactedValue {
		t.Fatalf("config_labels = %#v, want non-allowlisted label redacted", labels)
	}
	if strings.Contains(toString(payload), "do-not-leak") {
		t.Fatalf("payload leaked a non-allowlisted value: %#v", payload)
	}
	subject, _ := payload["subject"].(map[string]any)
	if subject["digest"] != provenanceSubject {
		t.Fatalf("subject = %#v", payload["subject"])
	}
	decoded, err := factschema.DecodeOCIImageManifest(envelopeOf(fact))
	if err != nil {
		t.Fatalf("DecodeOCIImageManifest() error = %v", err)
	}
	if decoded.SourceRevision == nil || *decoded.SourceRevision != "abc123" || decoded.Subject == nil {
		t.Fatalf("decoded manifest = %+v", decoded)
	}
}

func TestManifestEnvelopeFallsBackToDescriptorPlatformAndAnnotationCreated(t *testing.T) {
	t.Parallel()

	fact, err := NewManifestEnvelope(ManifestObservation{
		Repository:          provenanceRepository(),
		Descriptor:          Descriptor{Digest: provenanceChildDigest, MediaType: MediaTypeOCIImageManifest, Platform: Platform{OS: "windows", Architecture: "amd64"}},
		Annotations:         map[string]string{ociregistryv1.AnnotationCreated: "2026-01-01T00:00:00Z"},
		GenerationID:        "generation-1",
		CollectorInstanceID: "collector-1",
	})
	if err != nil {
		t.Fatalf("NewManifestEnvelope() error = %v", err)
	}
	if fact.Payload["os"] != "windows" || fact.Payload["architecture"] != "amd64" || fact.Payload["created"] != "2026-01-01T00:00:00Z" {
		t.Fatalf("payload = %#v", fact.Payload)
	}
	if _, ok := fact.Payload["variant"]; ok {
		t.Fatal("variant present, want omitted")
	}
}

func TestImageIndexEnvelopeCarriesAnnotationsAndPlatformManifests(t *testing.T) {
	t.Parallel()

	fact, err := NewImageIndexEnvelope(IndexObservation{
		Repository: provenanceRepository(),
		Descriptor: Descriptor{Digest: provenanceIndexDigest, MediaType: MediaTypeOCIImageIndex, SizeBytes: 900},
		Annotations: map[string]string{
			ociregistryv1.AnnotationSource:  "https://github.com/team/api",
			ociregistryv1.AnnotationCreated: "2026-12-02T00:00:00Z",
			"com.example.private":           "do-not-leak",
		},
		Subject:   &Descriptor{Digest: provenanceSubject, MediaType: MediaTypeOCIImageIndex},
		Manifests: []Descriptor{{Digest: provenanceChildDigest, MediaType: MediaTypeOCIImageManifest, Platform: Platform{OS: "linux", Architecture: "arm64"}}},
		PlatformManifests: []PlatformManifest{{
			Digest:       provenanceChildDigest,
			MediaType:    MediaTypeOCIImageManifest,
			Platform:     Platform{OS: "linux", Architecture: "arm64", Variant: "v8"},
			OSVersion:    "",
			ConfigDigest: provenanceConfig,
			Provenance: ImageProvenance{
				Created:          "2026-12-02T03:04:05Z",
				SourceRepository: "https://github.com/team/api",
				SourceRevision:   "abc123",
				BaseImageName:    "docker.io/library/alpine:3.20",
				BaseImageDigest:  provenanceBaseDigest,
			},
		}},
		GenerationID:        "generation-1",
		CollectorInstanceID: "collector-1",
	})
	if err != nil {
		t.Fatalf("NewImageIndexEnvelope() error = %v", err)
	}
	if fact.Payload["source_repository"] != "https://github.com/team/api" || fact.Payload["created"] != "2026-12-02T00:00:00Z" {
		t.Fatalf("payload = %#v", fact.Payload)
	}
	annotations, _ := fact.Payload["annotations"].(map[string]string)
	if annotations["com.example.private"] != RedactedValue {
		t.Fatalf("annotations = %#v, want redacted", annotations)
	}
	decoded, err := factschema.DecodeOCIImageIndex(envelopeOf(fact))
	if err != nil {
		t.Fatalf("DecodeOCIImageIndex() error = %v", err)
	}
	if len(decoded.PlatformManifests) != 1 {
		t.Fatalf("platform_manifests = %#v", decoded.PlatformManifests)
	}
	platform := decoded.PlatformManifests[0]
	want := map[string]string{
		"digest": provenanceChildDigest, "architecture": "arm64", "variant": "v8", "config_digest": provenanceConfig,
		"source_revision": "abc123", "base_image_digest": provenanceBaseDigest, "created": "2026-12-02T03:04:05Z",
	}
	got := map[string]string{
		"digest": deref(platform.Digest), "architecture": deref(platform.Architecture), "variant": deref(platform.Variant),
		"config_digest": deref(platform.ConfigDigest), "source_revision": deref(platform.SourceRevision),
		"base_image_digest": deref(platform.BaseImageDigest), "created": deref(platform.Created),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("platform manifest = %#v, want %#v", got, want)
	}
	if platform.OSVersion != nil {
		t.Fatalf("os_version = %q, want omitted", *platform.OSVersion)
	}
	if decoded.Subject == nil || deref(decoded.Subject.Digest) != provenanceSubject {
		t.Fatalf("subject = %#v", decoded.Subject)
	}
}

func TestDescriptorEnvelopeCarriesPlatformAndAnnotations(t *testing.T) {
	t.Parallel()

	fact, err := NewDescriptorEnvelope(DescriptorObservation{
		Repository: provenanceRepository(),
		Descriptor: Descriptor{
			Digest:      provenanceConfig,
			MediaType:   "application/vnd.oci.image.config.v1+json",
			Annotations: map[string]string{"com.example.x": "y"},
			Platform:    Platform{OS: "linux", Architecture: "amd64"},
		},
		GenerationID:        "generation-1",
		CollectorInstanceID: "collector-1",
	})
	if err != nil {
		t.Fatalf("NewDescriptorEnvelope() error = %v", err)
	}
	decoded, err := factschema.DecodeOCIImageDescriptor(envelopeOf(fact))
	if err != nil {
		t.Fatalf("DecodeOCIImageDescriptor() error = %v", err)
	}
	if deref(decoded.OS) != "linux" || deref(decoded.Architecture) != "amd64" || decoded.Variant != nil {
		t.Fatalf("decoded descriptor = %+v", decoded)
	}
	if decoded.Annotations["com.example.x"] != RedactedValue {
		t.Fatalf("annotations = %#v", decoded.Annotations)
	}
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func toString(value any) string {
	return fmt.Sprintf("%v", value)
}

func envelopeOf(fact sdk.Fact) factschema.Envelope {
	return factschema.Envelope{FactKind: fact.Kind, SchemaVersion: fact.SchemaVersion, Payload: fact.Payload}
}

// TestSanitizeMetadataValueStripsFragmentsAndSubstringKeys proves allowlisted
// annotation values get the shared sanitizer's tighter redaction: fragments
// are cleared and substring credential keys are dropped, while timestamps
// and revisions still pass through untouched.
func TestSanitizeMetadataValueStripsFragmentsAndSubstringKeys(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		value string
		want  string
	}{
		{"fragment stripped", "https://github.com/team/api#readme", "https://github.com/team/api"},
		{"substring key dropped", "https://example.com/hook?repo_token=abc&tab=1", "https://example.com/hook?tab=1"},
		{"timestamp kept", "2026-12-02T03:04:05Z", "2026-12-02T03:04:05Z"},
		{"revision kept", "0123abcd", "0123abcd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := SanitizeMetadataValue(tc.value); got != tc.want {
				t.Fatalf("SanitizeMetadataValue(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

func TestRedactedAnnotationsKeepsTimestampsAndStripsCredentials(t *testing.T) {
	t.Parallel()

	got := redactedAnnotations(map[string]string{
		ociregistryv1.AnnotationCreated:  "2026-12-02T03:04:05Z",
		ociregistryv1.AnnotationRevision: "0123abcd",
		ociregistryv1.AnnotationSource:   "https://user:secret@github.com/team/api?access_token=abc&tab=1",
		ociregistryv1.AnnotationBaseName: "user:secret@registry.example/base:1",
		"com.example.private":            "2026-12-02T03:04:05Z",
	})
	want := map[string]string{
		ociregistryv1.AnnotationCreated:  "2026-12-02T03:04:05Z",
		ociregistryv1.AnnotationRevision: "0123abcd",
		ociregistryv1.AnnotationSource:   "https://github.com/team/api?tab=1",
		ociregistryv1.AnnotationBaseName: "",
		"com.example.private":            RedactedValue,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("redactedAnnotations() = %#v, want %#v", got, want)
	}
}
