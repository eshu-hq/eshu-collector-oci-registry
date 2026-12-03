// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"slices"
	"strings"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/stableid"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

// ociReferenceDigest is one scanned reference and the manifest digest the
// registry reported for it. Digests exist only after buildFacts fetches
// manifests, so the scan records them there and the freshness hint is attached
// to the generation post-scan.
type ociReferenceDigest struct {
	repository string
	reference  string
	digest     string
	// digestWarning is empty when the digest came from the registry response,
	// WarningComputedManifestDigest when it was computed from manifest bytes,
	// or WarningMissingManifestDigest when no digest was available.
	digestWarning string
}

// ociReferrerIdentity is the stable identity of one emitted referrer fact:
// the subject it attests and the referrer descriptor that attests it. It
// covers attestation and signature truth that shares every reference digest,
// so a newly published referrer mints a new generation instead of skipping
// as unchanged (#8003 F1).
type ociReferrerIdentity struct {
	repositoryID  string
	subjectDigest string
	digest        string
	mediaType     string
	artifactType  string
}

// ociWarningOutcome is the stable outcome of one emitted collection warning:
// its code, human message, and subject digest. It covers referrer-API and
// config-blob warning truth that shares every reference digest, so a warning
// appearing, clearing, or changing text mints a new generation (#8003 F1).
type ociWarningOutcome struct {
	repositoryID string
	code         string
	message      string
	digest       string
}

// ociFreshnessHint returns the stable content digest for one single-repository
// scan (#8003): the sorted reference-to-digest pairs, the per-reference digest
// provenance (so a digest-missing warning cannot masquerade as an unchanged
// tick), the sorted referrer identities (so a new attestation cannot hide
// behind unchanged digests), the sorted warning outcomes (so referrer-API and
// config-blob warning drift cannot hide either), and whether the tag list was
// truncated. It never covers observation timestamps, so identical registry
// state at different ticks shares one hint and the store can skip the
// duplicate generation.
func ociFreshnessHint(references []ociReferenceDigest, referrers []ociReferrerIdentity, warnings []ociWarningOutcome, tagListTruncated bool) string {
	ordered := slices.Clone(references)
	slices.SortFunc(ordered, func(a, b ociReferenceDigest) int {
		return strings.Compare(a.reference, b.reference)
	})
	entries := make([]map[string]any, 0, len(ordered))
	for _, ref := range ordered {
		entries = append(entries, map[string]any{
			"digest":         ref.digest,
			"digest_warning": ref.digestWarning,
			"reference":      ref.reference,
		})
	}
	orderedReferrers := sortReferrerIdentities(referrers, false)
	referrerEntries := make([]map[string]any, 0, len(orderedReferrers))
	for _, referrer := range orderedReferrers {
		referrerEntries = append(referrerEntries, map[string]any{
			"artifact_type":  referrer.artifactType,
			"digest":         referrer.digest,
			"media_type":     referrer.mediaType,
			"subject_digest": referrer.subjectDigest,
		})
	}
	orderedWarnings := sortWarningOutcomes(warnings, false)
	warningEntries := make([]map[string]any, 0, len(orderedWarnings))
	for _, warning := range orderedWarnings {
		warningEntries = append(warningEntries, map[string]any{
			"code":    warning.code,
			"digest":  warning.digest,
			"message": warning.message,
		})
	}
	return stableid.StableID("oci-registry.collection.freshness", map[string]any{
		"references":         entries,
		"referrers":          referrerEntries,
		"tag_list_truncated": tagListTruncated,
		"warning_outcomes":   warningEntries,
	})
}

// ociDiscoveryScanFreshnessHint returns the stable content digest for one
// multi-repository discovery scan: the sorted discovered repository list (so
// adding or deleting even an empty 0-tag repository changes the hint), the
// repository-list truncation flag, per-repository reference digests, per-repo
// referrer identities, and per-repo/scope warning outcomes.
func ociDiscoveryScanFreshnessHint(
	repositories []string,
	references []ociReferenceDigest,
	facts []sdk.Fact,
	tagListTruncated bool,
	repoListTruncated bool,
) string {
	orderedRepos := slices.Clone(repositories)
	slices.Sort(orderedRepos)

	orderedRefs := slices.Clone(references)
	slices.SortFunc(orderedRefs, func(a, b ociReferenceDigest) int {
		if c := strings.Compare(a.repository, b.repository); c != 0 {
			return c
		}
		return strings.Compare(a.reference, b.reference)
	})
	refEntries := make([]map[string]any, 0, len(orderedRefs))
	for _, ref := range orderedRefs {
		refEntries = append(refEntries, map[string]any{
			"digest":         ref.digest,
			"digest_warning": ref.digestWarning,
			"reference":      ref.reference,
			"repository":     ref.repository,
		})
	}

	orderedReferrers := sortReferrerIdentities(ociReferrerIdentities(facts), true)
	referrerEntries := make([]map[string]any, 0, len(orderedReferrers))
	for _, referrer := range orderedReferrers {
		referrerEntries = append(referrerEntries, map[string]any{
			"artifact_type":  referrer.artifactType,
			"digest":         referrer.digest,
			"media_type":     referrer.mediaType,
			"repository_id":  referrer.repositoryID,
			"subject_digest": referrer.subjectDigest,
		})
	}

	orderedWarnings := sortWarningOutcomes(ociWarningOutcomes(facts), true)
	warningEntries := make([]map[string]any, 0, len(orderedWarnings))
	for _, warning := range orderedWarnings {
		warningEntries = append(warningEntries, map[string]any{
			"code":          warning.code,
			"digest":        warning.digest,
			"message":       warning.message,
			"repository_id": warning.repositoryID,
		})
	}

	return stableid.StableID("oci-registry.collection.freshness", map[string]any{
		"references":                refEntries,
		"referrers":                 referrerEntries,
		"repositories":              orderedRepos,
		"repository_list_truncated": repoListTruncated,
		"tag_list_truncated":        tagListTruncated,
		"warning_outcomes":          warningEntries,
	})
}

// ociScanFreshnessHint folds the reference digests plus the referrer and
// warning truth the scan actually emitted, so new attestations and
// referrer/config warning drift mint instead of skipping as unchanged
// (#8003 F1). Call it after the truncation warning is appended so that
// outcome is covered too.
func ociScanFreshnessHint(references []ociReferenceDigest, facts []sdk.Fact, tagListTruncated bool) string {
	return ociFreshnessHint(references, ociReferrerIdentities(facts), ociWarningOutcomes(facts), tagListTruncated)
}

func sortReferrerIdentities(referrers []ociReferrerIdentity, includeRepo bool) []ociReferrerIdentity {
	ordered := slices.Clone(referrers)
	slices.SortFunc(ordered, func(a, b ociReferrerIdentity) int {
		if includeRepo {
			if c := strings.Compare(a.repositoryID, b.repositoryID); c != 0 {
				return c
			}
		}
		if c := strings.Compare(a.subjectDigest, b.subjectDigest); c != 0 {
			return c
		}
		if c := strings.Compare(a.digest, b.digest); c != 0 {
			return c
		}
		if c := strings.Compare(a.mediaType, b.mediaType); c != 0 {
			return c
		}
		return strings.Compare(a.artifactType, b.artifactType)
	})
	return ordered
}

func sortWarningOutcomes(warnings []ociWarningOutcome, includeRepo bool) []ociWarningOutcome {
	ordered := slices.Clone(warnings)
	slices.SortFunc(ordered, func(a, b ociWarningOutcome) int {
		if includeRepo {
			if c := strings.Compare(a.repositoryID, b.repositoryID); c != 0 {
				return c
			}
		}
		if c := strings.Compare(a.code, b.code); c != 0 {
			return c
		}
		if c := strings.Compare(a.message, b.message); c != 0 {
			return c
		}
		return strings.Compare(a.digest, b.digest)
	})
	return ordered
}

// ociReferrerIdentities extracts the stable referrer identities from the
// emitted envelopes, so the freshness hint covers the referrer truth the scan
// actually reported.
func ociReferrerIdentities(facts []sdk.Fact) []ociReferrerIdentity {
	identities := make([]ociReferrerIdentity, 0, len(facts))
	for _, fact := range facts {
		if fact.Kind != oci.FactKindReferrer {
			continue
		}
		identities = append(identities, ociReferrerIdentity{
			repositoryID:  payloadString(fact.Payload, "repository_id"),
			subjectDigest: payloadString(fact.Payload, "subject_digest"),
			digest:        payloadString(fact.Payload, "referrer_digest"),
			mediaType:     payloadString(fact.Payload, "referrer_media_type"),
			artifactType:  payloadString(fact.Payload, "artifact_type"),
		})
	}
	return identities
}

// ociWarningOutcomes extracts the stable warning outcomes from the emitted
// envelopes, so the freshness hint covers the referrer-API and config-blob
// warning truth the scan actually reported.
func ociWarningOutcomes(facts []sdk.Fact) []ociWarningOutcome {
	outcomes := make([]ociWarningOutcome, 0, len(facts))
	for _, fact := range facts {
		if fact.Kind != oci.FactKindWarning {
			continue
		}
		outcomes = append(outcomes, ociWarningOutcome{
			repositoryID: payloadString(fact.Payload, "repository_id"),
			code:         payloadString(fact.Payload, "warning_code"),
			message:      payloadString(fact.Payload, "message"),
			digest:       payloadString(fact.Payload, "digest"),
		})
	}
	return outcomes
}

func payloadString(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	value, ok := payload[key].(string)
	if !ok {
		return ""
	}
	return value
}
