// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

const (
	// maxIndexDepth bounds how many image index levels below a tagged
	// reference the scan descends into. The tagged reference is depth 0, so
	// a tagged index's children are depth 1.
	maxIndexDepth = 2
	// maxChildManifestsPerIndex bounds the child manifests fetched for one
	// image index. Children past the bound keep their index platform
	// selector in platform_manifests but are not fetched.
	maxChildManifestsPerIndex = 32
	// maxChildManifestsPerScan bounds child manifest fetches across one
	// repository scan (each costs a manifest, a config blob, and a referrers
	// request).
	maxChildManifestsPerScan = 1024
)

// errManifestUnparseable marks a manifest body that is not valid JSON.
var errManifestUnparseable = errors.New("manifest body is not valid JSON")

// deferredManifest holds the facts built for one fetched index child. They
// are appended after every tagged reference, so a tag that names the child
// digest directly owns its manifest fact (and source_tag).
type deferredManifest struct {
	digest string
	facts  []sdk.Fact
}

// manifestScan accumulates the facts of one repository scan. It is used by a
// single goroutine.
type manifestScan struct {
	source              *Source
	client              RegistryClient
	target              TargetConfig
	collectorInstanceID string
	generationID        string
	observedAt          time.Time

	facts           []sdk.Fact
	refDigests      []ociReferenceDigest
	seenManifests   map[string]struct{}
	seenDescriptors map[string]struct{}
	seenWarnings    map[string]struct{}
	seenReferrers   map[string]struct{}
	// summaries caches the platform summary of every manifest already
	// described in this scan whose body was verified against its digest,
	// keyed by normalized digest. An index child reuses only these.
	summaries map[string]oci.PlatformManifest
	// unavailable holds child digests whose fetch already became a warning,
	// so an index sharing that child does not refetch it.
	unavailable map[string]struct{}
	deferred    []deferredManifest

	childFetches       int
	childrenSkipped    int
	referrersTruncated int
}

func (m *manifestScan) appendUnique(seen map[string]struct{}, fact sdk.Fact) {
	if _, dup := seen[fact.StableKey]; dup {
		return
	}
	seen[fact.StableKey] = struct{}{}
	m.facts = append(m.facts, fact)
}

func (m *manifestScan) warning(code, message, digest string) error {
	fact, err := m.source.warningFact(m.target, m.collectorInstanceID, m.generationID, m.observedAt, code, message, digest)
	if err != nil {
		return err
	}
	m.appendUnique(m.seenWarnings, fact)
	return nil
}

// scanReference fetches and describes one tagged or configured reference.
// A deterministic per-reference failure becomes a scoped warning; only
// cancellation and transient registry failures abort the repository.
func (m *manifestScan) scanReference(ctx context.Context, reference string) error {
	manifest, err := m.client.GetManifest(ctx, m.target.Repository, reference)
	if err != nil {
		return m.referenceFailure(ctx, reference, err)
	}
	mediaType, parsed, err := parseManifest(manifest)
	if err != nil {
		return m.referenceFailure(ctx, reference, fmt.Errorf("%w: %w", errManifestUnparseable, err))
	}
	digest, digestWarning, ok := manifestDigest(manifest)
	if !ok {
		m.refDigests = append(m.refDigests, ociReferenceDigest{repository: m.target.Repository, reference: reference, digestWarning: oci.WarningMissingManifestDigest})
		return m.warning(oci.WarningMissingManifestDigest, reference, "")
	}
	normalizedDigest := strings.ToLower(strings.TrimSpace(digest))
	m.refDigests = append(m.refDigests, ociReferenceDigest{repository: m.target.Repository, reference: reference, digest: normalizedDigest, digestWarning: digestWarning})
	if digestWarning != "" {
		if err := m.warning(digestWarning, reference, digest); err != nil {
			return err
		}
	}
	tagFact, err := oci.NewTagObservationEnvelope(oci.TagObservation{
		Repository:          m.target.identity(),
		ScopeID:             m.target.ScopeIDOverride,
		Tag:                 reference,
		Digest:              digest,
		MediaType:           mediaType,
		GenerationID:        m.generationID,
		CollectorInstanceID: m.collectorInstanceID,
		FencingToken:        m.target.FencingToken,
		ObservedAt:          m.observedAt,
		SourceURI:           m.target.SourceURI,
	})
	if err != nil {
		return err
	}
	m.facts = append(m.facts, tagFact)

	// Multiple tags often resolve to one digest. Every tag observation is
	// emitted above, but digest-addressed facts are emitted once per scan so
	// stable keys never collide on differing source_tag values.
	if _, seen := m.seenManifests[normalizedDigest]; seen {
		return nil
	}
	m.seenManifests[normalizedDigest] = struct{}{}
	descriptor := oci.Descriptor{Digest: digest, MediaType: mediaType, SizeBytes: manifest.SizeBytes, ArtifactType: parsed.ArtifactType}
	// A tag fetch trusts the registry's digest header, so its summary is
	// reusable by an index child only when the body hashes to that digest;
	// otherwise the child is fetched and verified by digest.
	verified := bodyDigest(manifest.Body) == normalizedDigest
	facts, _, err := m.describe(ctx, reference, descriptor, parsed, 0, verified)
	if err != nil {
		return err
	}
	m.facts = append(m.facts, facts...)
	return m.appendReferrers(ctx, descriptor)
}

// referenceFailure turns a failed reference fetch into a repository-scoped
// missing_manifest_digest warning (the warning code core already treats as a
// repository-wide retirement hold) and records the reference in the
// freshness inputs, so a recovered reference mints a new generation.
// Cancellation and transient failures return so the target is retried whole.
func (m *manifestScan) referenceFailure(ctx context.Context, reference string, err error) error {
	if fatalScanError(ctx, err) {
		return fmt.Errorf("get OCI manifest: %w", err)
	}
	class := manifestFailureClass(err)
	m.source.logManifestFailure(ctx, m.target, "reference", class)
	m.refDigests = append(m.refDigests, ociReferenceDigest{repository: m.target.Repository, reference: reference, digestWarning: oci.WarningMissingManifestDigest + ":" + class})
	return m.warning(oci.WarningMissingManifestDigest, reference+" manifest unavailable ("+class+")", "")
}

// describe builds the facts for one fetched manifest or index and returns its
// platform summary. Child manifests of an index are fetched within the depth
// and fetch bounds; their facts are deferred. The summary is cached for reuse
// by later index children only when verified reports that the body hashed to
// the descriptor's digest.
func (m *manifestScan) describe(
	ctx context.Context,
	sourceTag string,
	descriptor oci.Descriptor,
	parsed parsedManifest,
	depth int,
	verified bool,
) ([]sdk.Fact, oci.PlatformManifest, error) {
	annotations := oci.MergeAnnotations(descriptor.Annotations, parsed.Annotations)
	summary := oci.PlatformManifest{
		Digest:    descriptor.Digest,
		MediaType: descriptor.MediaType,
		Platform:  descriptor.Platform,
		OSVersion: descriptor.Platform.OSVersion,
	}
	var facts []sdk.Fact
	if mediaFamily(descriptor.MediaType) == "image_index" {
		platforms, err := m.indexChildren(ctx, parsed.Manifests, depth)
		if err != nil {
			return nil, summary, err
		}
		fact, err := oci.NewImageIndexEnvelope(oci.IndexObservation{
			Repository:          m.target.identity(),
			ScopeID:             m.target.ScopeIDOverride,
			Descriptor:          descriptor,
			Manifests:           parsed.Manifests,
			Annotations:         parsed.Annotations,
			Subject:             parsed.Subject,
			PlatformManifests:   platforms,
			GenerationID:        m.generationID,
			CollectorInstanceID: m.collectorInstanceID,
			FencingToken:        m.target.FencingToken,
			ObservedAt:          m.observedAt,
			SourceURI:           m.target.SourceURI,
		})
		if err != nil {
			return nil, summary, err
		}
		facts = []sdk.Fact{fact}
		summary.Provenance = oci.ResolveImageProvenance(annotations, nil)
	} else {
		labels, imageConfig, warnings, err := m.source.configProvenance(ctx, m.client, m.target, m.collectorInstanceID, m.generationID, m.observedAt, parsed.Config)
		if err != nil {
			return nil, summary, err
		}
		for _, warning := range warnings {
			m.appendUnique(m.seenWarnings, warning)
		}
		parsed.ConfigLabels = labels
		parsed.ImageConfig = imageConfig
		facts, err = m.source.manifestFacts(m.target, m.collectorInstanceID, m.generationID, m.observedAt, sourceTag, descriptor, parsed, m.seenDescriptors)
		if err != nil {
			return nil, summary, err
		}
		summary.ConfigDigest = parsed.Config.Digest
		summary.Platform = oci.Platform{
			OS:           firstNonBlank(imageConfig.OS, descriptor.Platform.OS),
			Architecture: firstNonBlank(imageConfig.Architecture, descriptor.Platform.Architecture),
			Variant:      firstNonBlank(imageConfig.Variant, descriptor.Platform.Variant),
		}
		summary.OSVersion = firstNonBlank(descriptor.Platform.OSVersion, imageConfig.OSVersion)
		summary.Provenance = oci.ResolveImageProvenance(annotations, labels)
		if created := oci.SanitizeMetadataValue(imageConfig.Created); created != "" {
			summary.Provenance.Created = created
		}
	}
	if verified {
		m.summaries[strings.ToLower(strings.TrimSpace(descriptor.Digest))] = summary
	}
	return facts, summary, nil
}

// indexChildren returns one platform summary per index entry, in index
// order, fetching each manifest or index child within the bounds.
func (m *manifestScan) indexChildren(ctx context.Context, children []oci.Descriptor, depth int) ([]oci.PlatformManifest, error) {
	platforms := make([]oci.PlatformManifest, 0, len(children))
	fetchedHere := 0
	for _, child := range children {
		selector := oci.PlatformManifest{
			Digest:    child.Digest,
			MediaType: child.MediaType,
			Platform:  child.Platform,
			OSVersion: child.Platform.OSVersion,
		}
		family := mediaFamily(child.MediaType)
		digest := strings.ToLower(strings.TrimSpace(child.Digest))
		if (family != "image_manifest" && family != "image_index") || !m.validDescriptor(digest, child.MediaType) {
			platforms = append(platforms, selector)
			continue
		}
		if cached, ok := m.summaries[digest]; ok {
			platforms = append(platforms, mergePlatformSummary(selector, cached))
			continue
		}
		if _, failed := m.unavailable[digest]; failed {
			platforms = append(platforms, selector)
			continue
		}
		if depth >= maxIndexDepth || fetchedHere >= maxChildManifestsPerIndex || m.childFetches >= maxChildManifestsPerScan {
			m.childrenSkipped++
			platforms = append(platforms, selector)
			continue
		}
		fetchedHere++
		fetched, ok, err := m.fetchChild(ctx, child, digest, depth+1)
		if err != nil {
			return nil, err
		}
		if ok {
			selector = mergePlatformSummary(selector, fetched)
		}
		platforms = append(platforms, selector)
	}
	return platforms, nil
}

// fetchChild fetches one index child by digest, describes it, defers its
// manifest facts, and reads its referrers. It reports false when the child
// was unavailable and became a digest-scoped warning.
func (m *manifestScan) fetchChild(ctx context.Context, child oci.Descriptor, digest string, depth int) (oci.PlatformManifest, bool, error) {
	m.childFetches++
	response, err := m.client.GetManifest(ctx, m.target.Repository, digest)
	if err != nil {
		return oci.PlatformManifest{}, false, m.childFailure(ctx, digest, err)
	}
	if len(response.Body) == 0 {
		return oci.PlatformManifest{}, false, m.childFailure(ctx, digest, errManifestUnparseable)
	}
	mediaType, parsed, err := parseManifest(response)
	if err != nil {
		return oci.PlatformManifest{}, false, m.childFailure(ctx, digest, fmt.Errorf("%w: %w", errManifestUnparseable, err))
	}
	// A child is addressed by digest, so its body must hash to that digest
	// whatever the registry's digest header says; a header alone would let a
	// registry attach a substituted body's platform and provenance to it.
	if reported := strings.ToLower(strings.TrimSpace(response.Digest)); (reported != "" && reported != digest) || bodyDigest(response.Body) != digest {
		return oci.PlatformManifest{}, false, fmt.Errorf("get OCI child manifest: %w", distribution.ErrDigestIntegrity)
	}
	sizeBytes := response.SizeBytes
	if sizeBytes == 0 {
		sizeBytes = child.SizeBytes
	}
	descriptor := oci.Descriptor{
		Digest:       digest,
		MediaType:    firstNonBlank(mediaType, child.MediaType),
		SizeBytes:    sizeBytes,
		ArtifactType: firstNonBlank(parsed.ArtifactType, child.ArtifactType),
		Annotations:  child.Annotations,
		Platform:     child.Platform,
	}
	facts, summary, err := m.describe(ctx, "", descriptor, parsed, depth, true)
	if err != nil {
		return oci.PlatformManifest{}, false, err
	}
	m.deferred = append(m.deferred, deferredManifest{digest: digest, facts: facts})
	if err := m.appendReferrers(ctx, descriptor); err != nil {
		return oci.PlatformManifest{}, false, err
	}
	return summary, true, nil
}

func (m *manifestScan) childFailure(ctx context.Context, digest string, err error) error {
	if fatalScanError(ctx, err) {
		return fmt.Errorf("get OCI child manifest: %w", err)
	}
	class := manifestFailureClass(err)
	m.unavailable[digest] = struct{}{}
	m.source.logManifestFailure(ctx, m.target, "index_child", class)
	return m.warning(oci.WarningMissingManifestDigest, "child manifest unavailable ("+class+")", digest)
}

func (m *manifestScan) appendReferrers(ctx context.Context, subject oci.Descriptor) error {
	facts, truncated, err := m.source.referrerFacts(ctx, m.client, m.target, m.collectorInstanceID, m.generationID, m.observedAt, subject)
	if err != nil {
		return err
	}
	if truncated {
		m.referrersTruncated++
	}
	for _, fact := range facts {
		if fact.Kind == oci.FactKindWarning {
			m.appendUnique(m.seenWarnings, fact)
			continue
		}
		m.appendUnique(m.seenReferrers, fact)
	}
	return nil
}

// flushDeferred appends deferred child facts. A child digest that a tagged
// reference also named keeps the tagged manifest fact; its descriptor facts
// are still appended because the tagged pass skipped descriptors the child
// pass had already claimed.
func (m *manifestScan) flushDeferred() {
	for _, deferred := range m.deferred {
		_, tagged := m.seenManifests[deferred.digest]
		for _, fact := range deferred.facts {
			if tagged && (fact.Kind == oci.FactKindManifest || fact.Kind == oci.FactKindIndex) {
				continue
			}
			m.facts = append(m.facts, fact)
		}
		m.seenManifests[deferred.digest] = struct{}{}
	}
	m.deferred = nil
}

// validDescriptor reports whether an index entry has a digest and media type
// the envelopes accept, so a malformed entry stays a selector-only summary
// instead of failing the scan.
func (m *manifestScan) validDescriptor(digest, mediaType string) bool {
	_, err := oci.NormalizeDescriptorIdentity(oci.DescriptorIdentity{Repository: m.target.identity(), Digest: digest, MediaType: mediaType})
	return err == nil
}

// mergePlatformSummary overlays a fetched or cached summary on the index
// selector, keeping selector fields the fetched manifest did not report.
func mergePlatformSummary(selector, fetched oci.PlatformManifest) oci.PlatformManifest {
	merged := fetched
	merged.Digest = firstNonBlank(fetched.Digest, selector.Digest)
	merged.MediaType = firstNonBlank(fetched.MediaType, selector.MediaType)
	merged.Platform.OS = firstNonBlank(fetched.Platform.OS, selector.Platform.OS)
	merged.Platform.Architecture = firstNonBlank(fetched.Platform.Architecture, selector.Platform.Architecture)
	merged.Platform.Variant = firstNonBlank(fetched.Platform.Variant, selector.Platform.Variant)
	merged.OSVersion = firstNonBlank(fetched.OSVersion, selector.OSVersion)
	return merged
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
