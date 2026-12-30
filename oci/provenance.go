// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package oci

import (
	"strings"

	"github.com/eshu-hq/eshu-sdk/collector/urlredact"
	ociregistryv1 "github.com/eshu-hq/eshu-sdk/factschema/ociregistry/v1"
)

// ResolveImageProvenance reads the standard OCI provenance keys from a
// manifest's or index's annotations, falling back to the same keys as image
// config labels (the form most build tools write). Values pass through the
// same URL sanitizer as allowlisted annotations, so userinfo and credential
// query parameters never reach a fact.
func ResolveImageProvenance(annotations, labels map[string]string) ImageProvenance {
	pick := func(key string) string {
		if value := strings.TrimSpace(annotations[key]); value != "" {
			return SanitizeMetadataValue(value)
		}
		return SanitizeMetadataValue(labels[key])
	}
	return ImageProvenance{
		Created:          pick(ociregistryv1.AnnotationCreated),
		Licenses:         pick(ociregistryv1.AnnotationLicenses),
		Vendor:           pick(ociregistryv1.AnnotationVendor),
		BaseImageName:    pick(ociregistryv1.AnnotationBaseName),
		BaseImageDigest:  pick(ociregistryv1.AnnotationBaseDigest),
		SourceRepository: pick(ociregistryv1.AnnotationSource),
		SourceRevision:   pick(ociregistryv1.AnnotationRevision),
	}
}

// MergeAnnotations returns base overlaid with override; override wins on a
// shared key. It returns nil when both are empty.
func MergeAnnotations(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	merged := make(map[string]string, len(base)+len(override))
	for key, value := range base {
		merged[key] = value
	}
	for key, value := range override {
		merged[key] = value
	}
	return merged
}

func typedPlatformManifests(manifests []PlatformManifest) []ociregistryv1.PlatformManifest {
	if len(manifests) == 0 {
		return nil
	}
	typed := make([]ociregistryv1.PlatformManifest, 0, len(manifests))
	for _, manifest := range manifests {
		digest, _ := normalizeDigest(manifest.Digest)
		configDigest, _ := normalizeDigest(manifest.ConfigDigest)
		typed = append(typed, ociregistryv1.PlatformManifest{
			Digest:           optionalString(digest),
			MediaType:        optionalString(manifest.MediaType),
			OS:               optionalString(manifest.Platform.OS),
			Architecture:     optionalString(manifest.Platform.Architecture),
			Variant:          optionalString(manifest.Platform.Variant),
			OSVersion:        optionalString(manifest.OSVersion),
			ConfigDigest:     optionalString(configDigest),
			Created:          optionalString(manifest.Provenance.Created),
			BaseImageName:    optionalString(manifest.Provenance.BaseImageName),
			BaseImageDigest:  optionalString(manifest.Provenance.BaseImageDigest),
			SourceRepository: optionalString(manifest.Provenance.SourceRepository),
			SourceRevision:   optionalString(manifest.Provenance.SourceRevision),
		})
	}
	return typed
}

// typedSubject returns the typed subject descriptor, or nil when the subject
// is absent or carries no digest.
func typedSubject(subject *Descriptor) *ociregistryv1.Descriptor {
	if subject == nil || strings.TrimSpace(subject.Digest) == "" {
		return nil
	}
	return typedDescriptorPtr(*subject)
}

// SanitizeMetadataValue returns an allowlisted annotation or label value
// that is safe to publish. A value that can carry a URL or userinfo ("://" or
// "@") goes through urlredact.SanitizeURL, which strips userinfo, fragments,
// and credential query parameters and fails closed on anything it cannot
// parse. Any other value (an RFC 3339 timestamp, a revision, an SPDX
// expression) cannot carry a credential URL and is kept as written;
// SanitizeURL would otherwise blank a timestamp, which net/url rejects as a
// URL.
func SanitizeMetadataValue(value string) string {
	trimmed := strings.TrimSpace(value)
	if strings.Contains(trimmed, "://") || strings.Contains(trimmed, "@") {
		return urlredact.SanitizeURL(trimmed)
	}
	return trimmed
}

// optionalString returns nil for a blank value so optional typed fields are
// omitted instead of emitted as empty strings.
func optionalString(value string) *string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// redactedAnnotations keeps allowlisted annotation or label keys with their
// URL-sanitized value and replaces every other value with RedactedValue, so a
// consumer sees which keys exist without receiving arbitrary label content.
func redactedAnnotations(input map[string]string) map[string]string {
	if len(input) == 0 {
		return nil
	}
	output := make(map[string]string, len(input))
	for key, value := range input {
		if knownAnnotation(key) {
			output[key] = SanitizeMetadataValue(value)
			continue
		}
		output[key] = RedactedValue
	}
	return output
}

func knownAnnotation(key string) bool {
	switch key {
	case ociregistryv1.AnnotationCreated,
		ociregistryv1.AnnotationSource,
		ociregistryv1.AnnotationRevision,
		ociregistryv1.AnnotationLicenses,
		ociregistryv1.AnnotationVendor,
		ociregistryv1.AnnotationBaseName,
		ociregistryv1.AnnotationBaseDigest,
		"org.opencontainers.image.description",
		"org.opencontainers.image.documentation",
		"org.opencontainers.image.title",
		"org.opencontainers.image.url",
		"org.opencontainers.image.version",
		"org.label-schema.build-date",
		"org.label-schema.vcs-ref",
		"org.label-schema.vcs-url":
		return true
	default:
		return false
	}
}
