// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package oci

import (
	"strings"

	sdk "github.com/eshu-hq/eshu-sdk/collector"
	"github.com/eshu-hq/eshu-sdk/factschema"
	ociregistryv1 "github.com/eshu-hq/eshu-sdk/factschema/ociregistry/v1"
)

// NewManifestEnvelope builds the durable image manifest fact for one digest.
// Platform fields come from the image config, falling back to the index
// descriptor's platform selector; created comes from the image config,
// falling back to the created annotation; the remaining provenance fields come
// from the manifest annotations, falling back to config labels.
func NewManifestEnvelope(observation ManifestObservation) (sdk.Fact, error) {
	repository, descriptor, err := normalizedDescriptor(observation.Repository, observation.Descriptor)
	if err != nil {
		return sdk.Fact{}, err
	}
	if err := validateBoundary(observation.GenerationID, observation.CollectorInstanceID, "oci manifest observation"); err != nil {
		return sdk.Fact{}, err
	}
	annotations := MergeAnnotations(observation.Descriptor.Annotations, observation.Annotations)
	provenance := ResolveImageProvenance(annotations, observation.ConfigLabels)
	platform := observation.Descriptor.Platform
	payload, err := factschema.EncodeOCIImageManifest(ociregistryv1.ImageManifest{
		RepositoryID:        repository.RepositoryID,
		Digest:              descriptor.Digest,
		DescriptorID:        stringPtr(descriptor.DescriptorID),
		MediaType:           stringPtr(descriptor.MediaType),
		SizeBytes:           int64Ptr(observation.Descriptor.SizeBytes),
		ArtifactType:        stringPtr(strings.TrimSpace(observation.Descriptor.ArtifactType)),
		SourceTag:           stringPtr(strings.TrimSpace(observation.SourceTag)),
		Config:              typedDescriptorPtr(observation.Config),
		ConfigLabels:        redactedAnnotations(observation.ConfigLabels),
		Layers:              typedDescriptors(observation.Layers),
		CorrelationAnchors:  []string{repository.RepositoryID, descriptor.Digest},
		CollectorInstanceID: stringPtr(observation.CollectorInstanceID),
		Annotations:         redactedAnnotations(annotations),
		Subject:             typedSubject(observation.Subject),
		OS:                  optionalString(firstNonBlank(observation.ImageConfig.OS, platform.OS)),
		Architecture:        optionalString(firstNonBlank(observation.ImageConfig.Architecture, platform.Architecture)),
		Variant:             optionalString(firstNonBlank(observation.ImageConfig.Variant, platform.Variant)),
		Created:             optionalString(firstNonBlank(SanitizeMetadataValue(observation.ImageConfig.Created), provenance.Created)),
		Licenses:            optionalString(provenance.Licenses),
		Vendor:              optionalString(provenance.Vendor),
		BaseImageName:       optionalString(provenance.BaseImageName),
		BaseImageDigest:     optionalString(provenance.BaseImageDigest),
		SourceRepository:    optionalString(provenance.SourceRepository),
		SourceRevision:      optionalString(provenance.SourceRevision),
	})
	if err != nil {
		return sdk.Fact{}, err
	}
	payload["provider"] = string(repository.Provider)
	payload["registry"] = repository.Registry
	payload["repository"] = repository.Repository
	return newEnvelope(effectiveScopeID(observation.ScopeID, repository.ScopeID), FactKindManifest, SchemaVersion, descriptor.DescriptorID, observation.GenerationID, observation.ObservedAt, observation.SourceURI, descriptor.DescriptorID, payload), nil
}

// NewImageIndexEnvelope builds the durable image index fact for one digest.
// The index's own annotations supply its provenance fields; per-platform
// provenance rides on PlatformManifests.
func NewImageIndexEnvelope(observation IndexObservation) (sdk.Fact, error) {
	repository, descriptor, err := normalizedDescriptor(observation.Repository, observation.Descriptor)
	if err != nil {
		return sdk.Fact{}, err
	}
	if err := validateBoundary(observation.GenerationID, observation.CollectorInstanceID, "oci image index observation"); err != nil {
		return sdk.Fact{}, err
	}
	annotations := MergeAnnotations(observation.Descriptor.Annotations, observation.Annotations)
	provenance := ResolveImageProvenance(annotations, nil)
	payload := descriptorPayload(repository, descriptor, observation.Descriptor)
	payload["annotations"] = redactedAnnotations(annotations)
	payload["collector_instance_id"] = observation.CollectorInstanceID
	payload["manifests"] = descriptorMaps(observation.Manifests)
	payload["correlation_anchors"] = []string{repository.RepositoryID, descriptor.Digest}
	if err := mergeContractPayload(payload, func() (map[string]any, error) {
		return factschema.EncodeOCIImageIndex(ociregistryv1.ImageIndex{
			RepositoryID:        repository.RepositoryID,
			Digest:              descriptor.Digest,
			DescriptorID:        stringPtr(descriptor.DescriptorID),
			MediaType:           stringPtr(descriptor.MediaType),
			SizeBytes:           int64Ptr(observation.Descriptor.SizeBytes),
			ArtifactType:        stringPtr(strings.TrimSpace(observation.Descriptor.ArtifactType)),
			Manifests:           typedDescriptors(observation.Manifests),
			CorrelationAnchors:  []string{repository.RepositoryID, descriptor.Digest},
			CollectorInstanceID: stringPtr(observation.CollectorInstanceID),
			Subject:             typedSubject(observation.Subject),
			Created:             optionalString(provenance.Created),
			Licenses:            optionalString(provenance.Licenses),
			Vendor:              optionalString(provenance.Vendor),
			BaseImageName:       optionalString(provenance.BaseImageName),
			BaseImageDigest:     optionalString(provenance.BaseImageDigest),
			SourceRepository:    optionalString(provenance.SourceRepository),
			SourceRevision:      optionalString(provenance.SourceRevision),
			PlatformManifests:   typedPlatformManifests(observation.PlatformManifests),
		})
	}); err != nil {
		return sdk.Fact{}, err
	}
	return newEnvelope(effectiveScopeID(observation.ScopeID, repository.ScopeID), FactKindIndex, SchemaVersion, descriptor.DescriptorID, observation.GenerationID, observation.ObservedAt, observation.SourceURI, descriptor.DescriptorID, payload), nil
}
