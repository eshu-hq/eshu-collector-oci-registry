// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package oci

import (
	"time"

	ociregistryv1 "github.com/eshu-hq/eshu-sdk/factschema/ociregistry/v1"
)

// CollectorKind is the durable collector family name for OCI registry facts.
const CollectorKind = "oci_registry"

// SourceSystem is the source system name facts carry.
const SourceSystem = "oci_registry"

// SchemaVersion is the schema version of every emitted oci_registry fact.
const SchemaVersion = "1.0.0"

// Fact kinds this collector may emit. They are core-owned: the host requires
// a producer grant for each before accepting them from this component.
const (
	// FactKindRepository identifies one OCI registry repository configured
	// for observation.
	FactKindRepository = "oci_registry.repository"
	// FactKindTagObservation identifies one mutable tag-to-digest observation.
	FactKindTagObservation = "oci_registry.image_tag_observation"
	// FactKindManifest identifies one digest-addressed image manifest.
	FactKindManifest = "oci_registry.image_manifest"
	// FactKindIndex identifies one digest-addressed image index.
	FactKindIndex = "oci_registry.image_index"
	// FactKindDescriptor identifies one reusable OCI descriptor.
	FactKindDescriptor = "oci_registry.image_descriptor"
	// FactKindReferrer identifies one descriptor reported as a referrer.
	FactKindReferrer = "oci_registry.image_referrer"
	// FactKindWarning identifies one non-fatal OCI registry warning.
	FactKindWarning = "oci_registry.warning"
)

// FactKinds returns every fact kind this collector may emit, in emission
// order.
func FactKinds() []string {
	return []string{
		FactKindRepository,
		FactKindTagObservation,
		FactKindManifest,
		FactKindIndex,
		FactKindDescriptor,
		FactKindReferrer,
		FactKindWarning,
	}
}

// Provider identifies the registry provider adapter that reported evidence.
type Provider string

const (
	// ProviderDockerHub identifies Docker Hub registry repositories.
	ProviderDockerHub Provider = "dockerhub"
	// ProviderECR identifies Amazon Elastic Container Registry.
	ProviderECR Provider = "ecr"
	// ProviderGHCR identifies GitHub Container Registry repositories.
	ProviderGHCR Provider = "ghcr"
	// ProviderJFrog identifies JFrog Artifactory Docker/OCI repositories.
	ProviderJFrog Provider = "jfrog"
	// ProviderHarbor identifies Harbor OCI registry repositories.
	ProviderHarbor Provider = "harbor"
	// ProviderGoogleArtifactRegistry identifies Google Artifact Registry Docker repositories.
	ProviderGoogleArtifactRegistry Provider = "google_artifact_registry"
	// ProviderAzureContainerRegistry identifies Azure Container Registry repositories.
	ProviderAzureContainerRegistry Provider = "azure_container_registry"
)

// Visibility describes source-reported repository visibility.
type Visibility string

const (
	// VisibilityUnknown marks registries that did not report visibility.
	VisibilityUnknown Visibility = "unknown"
	// VisibilityPublic marks public repositories.
	VisibilityPublic Visibility = "public"
	// VisibilityPrivate marks private repositories.
	VisibilityPrivate Visibility = "private"
)

// AuthMode describes whether the repository was observed anonymously or with
// credentials.
type AuthMode string

const (
	// AuthModeUnknown marks registries that did not report auth mode.
	AuthModeUnknown AuthMode = "unknown"
	// AuthModeAnonymous marks anonymous observations.
	AuthModeAnonymous AuthMode = "anonymous"
	// AuthModeCredentialed marks credential-backed observations.
	AuthModeCredentialed AuthMode = "credentialed"
)

const (
	// MediaTypeOCIImageManifest is the OCI image manifest media type.
	MediaTypeOCIImageManifest = "application/vnd.oci.image.manifest.v1+json"
	// MediaTypeOCIImageIndex is the OCI image index media type.
	MediaTypeOCIImageIndex = "application/vnd.oci.image.index.v1+json"
	// MediaTypeDockerImageManifest is the Docker schema 2 image manifest media
	// type accepted by OCI Distribution-compatible registries.
	MediaTypeDockerImageManifest = "application/vnd.docker.distribution.manifest.v2+json"
	// MediaTypeDockerManifestList is the Docker schema 2 manifest-list media
	// type accepted by OCI Distribution-compatible registries.
	MediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	// IdentityStrengthWeakTag marks tag evidence as mutable and weak.
	IdentityStrengthWeakTag = "weak_tag"
	// RedactedValue replaces annotation values that are not allowlisted.
	RedactedValue = "[redacted]"
	// WarningUnsupportedReferrersAPI marks registries without Referrers API
	// support.
	WarningUnsupportedReferrersAPI = ociregistryv1.WarningCodeUnsupportedReferrersAPI
	// WarningComputedManifestDigest marks a manifest response whose digest had
	// to be computed from the body because no usable Docker-Content-Digest
	// header was present. Canonical private ECR content-addressed responses are
	// populated by ecr.ManifestDigestClient and do not emit this warning.
	WarningComputedManifestDigest = ociregistryv1.WarningCodeComputedManifestDigest
	// WarningConfigBlobUnavailable marks an image config blob that could not be
	// read without failing the registry scan.
	WarningConfigBlobUnavailable = ociregistryv1.WarningCodeConfigBlobUnavailable
	// WarningConfigBlobOversized marks an image config blob that exceeded the
	// collector's bounded provenance label read limit.
	WarningConfigBlobOversized = ociregistryv1.WarningCodeConfigBlobOversized
	// WarningTagListTruncated marks a repository whose discovered tag list
	// exceeded the configured bounded collection window.
	WarningTagListTruncated = ociregistryv1.WarningCodeTagListTruncated
	// WarningRepositoryListTruncated marks a registry or organization scope
	// whose discovered repository list exceeded the configured bounded
	// collection window.
	WarningRepositoryListTruncated = ociregistryv1.WarningCodeRepositoryListTruncated
	// WarningMissingManifestDigest marks a manifest response without a usable
	// header or computable body digest.
	WarningMissingManifestDigest = ociregistryv1.WarningCodeMissingManifestDigest
	// SeverityInfo marks informational warnings.
	SeverityInfo = "info"
	// ReferrersUnsupported records unsupported Referrers API state.
	ReferrersUnsupported = "unsupported"
)

// RepositoryIdentity is the raw registry/repository tuple observed from a
// provider.
type RepositoryIdentity struct {
	Provider   Provider
	Registry   string
	Repository string
}

// NormalizedRepositoryIdentity is the stable repository identity used in OCI
// registry fact keys and scope IDs.
type NormalizedRepositoryIdentity struct {
	Provider     Provider
	Registry     string
	Repository   string
	RepositoryID string
	ScopeID      string
}

// DescriptorIdentity is the raw digest identity for an OCI descriptor.
type DescriptorIdentity struct {
	Repository RepositoryIdentity
	Digest     string
	MediaType  string
}

// NormalizedDescriptorIdentity is the stable descriptor identity.
type NormalizedDescriptorIdentity struct {
	Repository   NormalizedRepositoryIdentity
	Digest       string
	MediaType    string
	DescriptorID string
}

// Platform describes a platform-specific manifest entry from an image index.
type Platform struct {
	OS           string
	Architecture string
	Variant      string
	// OSVersion is the index entry's "os.version" (set for Windows images).
	// It feeds PlatformManifest summaries and is not part of descriptor
	// platform maps.
	OSVersion string
}

// Descriptor is a digest-addressed OCI descriptor.
type Descriptor struct {
	Digest       string
	MediaType    string
	SizeBytes    int64
	ArtifactType string
	Annotations  map[string]string
	Platform     Platform
}

// ImageConfig is the redaction-safe platform and build-time subset of an OCI
// image config blob.
type ImageConfig struct {
	OS           string
	Architecture string
	Variant      string
	OSVersion    string
	Created      string
}

// ImageProvenance is the build and base-image provenance read from the
// standard OCI annotation keys (ociregistryv1.ProvenanceAnnotationKeys) on a
// manifest or index, or from the same keys as image config labels.
type ImageProvenance struct {
	Created          string
	Licenses         string
	Vendor           string
	BaseImageName    string
	BaseImageDigest  string
	SourceRepository string
	SourceRevision   string
}

// PlatformManifest summarizes one child manifest of an image index: the
// platform selector read from the index plus the config digest, build time,
// and provenance read from the fetched child. A child the collector did not
// fetch carries only its index descriptor fields.
type PlatformManifest struct {
	Digest       string
	MediaType    string
	Platform     Platform
	OSVersion    string
	ConfigDigest string
	Provenance   ImageProvenance
}

// RepositoryObservation is one repository ready for envelope emission.
type RepositoryObservation struct {
	Identity            RepositoryIdentity
	ScopeID             string
	GenerationID        string
	CollectorInstanceID string
	FencingToken        int64
	ObservedAt          time.Time
	Visibility          Visibility
	AuthMode            AuthMode
	SourceURI           string
}

// TagObservation is one mutable tag-to-digest observation.
type TagObservation struct {
	Repository          RepositoryIdentity
	ScopeID             string
	Tag                 string
	Digest              string
	MediaType           string
	PreviousDigest      string
	Mutated             bool
	GenerationID        string
	CollectorInstanceID string
	FencingToken        int64
	ObservedAt          time.Time
	SourceURI           string
}

// ManifestObservation is one digest-addressed image manifest observation.
type ManifestObservation struct {
	Repository RepositoryIdentity
	ScopeID    string
	Descriptor Descriptor
	// Annotations are the manifest's own top-level annotations. Descriptor
	// annotations (from an index entry) are merged under them.
	Annotations map[string]string
	// Subject is the manifest's OCI subject descriptor, when set.
	Subject             *Descriptor
	Config              Descriptor
	ConfigLabels        map[string]string
	ImageConfig         ImageConfig
	Layers              []Descriptor
	SourceTag           string
	GenerationID        string
	CollectorInstanceID string
	FencingToken        int64
	ObservedAt          time.Time
	SourceURI           string
}

// IndexObservation is one digest-addressed image index observation.
type IndexObservation struct {
	Repository RepositoryIdentity
	ScopeID    string
	Descriptor Descriptor
	Manifests  []Descriptor
	// Annotations are the index's own top-level annotations.
	Annotations map[string]string
	// Subject is the index's OCI subject descriptor, when set.
	Subject *Descriptor
	// PlatformManifests summarize the child manifests, in index order.
	PlatformManifests   []PlatformManifest
	GenerationID        string
	CollectorInstanceID string
	FencingToken        int64
	ObservedAt          time.Time
	SourceURI           string
}

// DescriptorObservation is one reusable descriptor observation.
type DescriptorObservation struct {
	Repository          RepositoryIdentity
	ScopeID             string
	Descriptor          Descriptor
	GenerationID        string
	CollectorInstanceID string
	FencingToken        int64
	ObservedAt          time.Time
	SourceURI           string
}

// ReferrerObservation is one descriptor reported as a referrer for a subject
// digest.
type ReferrerObservation struct {
	Repository          RepositoryIdentity
	ScopeID             string
	Subject             Descriptor
	Referrer            Descriptor
	SourceAPIPath       string
	GenerationID        string
	CollectorInstanceID string
	FencingToken        int64
	ObservedAt          time.Time
	SourceURI           string
}

// WarningObservation is one non-fatal OCI registry warning.
type WarningObservation struct {
	WarningKey          string
	WarningCode         string
	Severity            string
	Message             string
	Repository          *RepositoryIdentity
	ScopeID             string
	Provider            Provider
	Registry            string
	Digest              string
	GenerationID        string
	CollectorInstanceID string
	FencingToken        int64
	ObservedAt          time.Time
	SourceURI           string
}
