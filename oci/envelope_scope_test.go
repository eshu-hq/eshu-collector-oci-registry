// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package oci

import (
	"testing"
	"time"
)

func TestEnvelopeScopeIDOverridePreservesRepositoryIdentity(t *testing.T) {
	t.Parallel()

	const claimScope = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com"
	const repoID = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api"
	observedAt := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	repo := RepositoryIdentity{
		Provider:   ProviderECR,
		Registry:   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		Repository: "team/api",
	}
	digestA := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	digestC := "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

	repoFact, err := NewRepositoryEnvelope(RepositoryObservation{
		Identity:            repo,
		ScopeID:             claimScope,
		GenerationID:        "gen-1",
		CollectorInstanceID: "ecr-collector",
		ObservedAt:          observedAt,
		Visibility:          VisibilityPrivate,
		AuthMode:            AuthModeCredentialed,
		SourceURI:           "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
	})
	if err != nil {
		t.Fatalf("NewRepositoryEnvelope() error = %v", err)
	}
	tagFact, err := NewTagObservationEnvelope(TagObservation{
		Repository:          repo,
		ScopeID:             claimScope,
		Tag:                 "v1",
		Digest:              digestA,
		MediaType:           MediaTypeOCIImageManifest,
		GenerationID:        "gen-1",
		CollectorInstanceID: "ecr-collector",
		ObservedAt:          observedAt,
		SourceURI:           "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
	})
	if err != nil {
		t.Fatalf("NewTagObservationEnvelope() error = %v", err)
	}
	manifestFact, err := NewManifestEnvelope(ManifestObservation{
		Repository:          repo,
		ScopeID:             claimScope,
		Descriptor:          Descriptor{Digest: digestA, MediaType: MediaTypeOCIImageManifest, SizeBytes: 512},
		Config:              Descriptor{Digest: digestB, MediaType: "application/vnd.oci.image.config.v1+json", SizeBytes: 128},
		Layers:              []Descriptor{{Digest: digestC, MediaType: "application/vnd.oci.image.layer.v1.tar+gzip", SizeBytes: 256}},
		SourceTag:           "v1",
		GenerationID:        "gen-1",
		CollectorInstanceID: "ecr-collector",
		ObservedAt:          observedAt,
		SourceURI:           "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
	})
	if err != nil {
		t.Fatalf("NewManifestEnvelope() error = %v", err)
	}
	indexFact, err := NewImageIndexEnvelope(IndexObservation{
		Repository:          repo,
		ScopeID:             claimScope,
		Descriptor:          Descriptor{Digest: digestB, MediaType: MediaTypeOCIImageIndex, SizeBytes: 256},
		Manifests:           []Descriptor{{Digest: digestA, MediaType: MediaTypeOCIImageManifest, SizeBytes: 512}},
		GenerationID:        "gen-1",
		CollectorInstanceID: "ecr-collector",
		ObservedAt:          observedAt,
		SourceURI:           "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
	})
	if err != nil {
		t.Fatalf("NewImageIndexEnvelope() error = %v", err)
	}
	descriptorFact, err := NewDescriptorEnvelope(DescriptorObservation{
		Repository:          repo,
		ScopeID:             claimScope,
		Descriptor:          Descriptor{Digest: digestC, MediaType: "application/vnd.oci.image.layer.v1.tar+gzip", SizeBytes: 256},
		GenerationID:        "gen-1",
		CollectorInstanceID: "ecr-collector",
		ObservedAt:          observedAt,
		SourceURI:           "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
	})
	if err != nil {
		t.Fatalf("NewDescriptorEnvelope() error = %v", err)
	}
	referrerFact, err := NewReferrerEnvelope(ReferrerObservation{
		Repository:          repo,
		ScopeID:             claimScope,
		Subject:             Descriptor{Digest: digestA, MediaType: MediaTypeOCIImageManifest},
		Referrer:            Descriptor{Digest: digestC, MediaType: MediaTypeOCIImageManifest, SizeBytes: 64},
		SourceAPIPath:       "/v2/<repository>/referrers/<digest>",
		GenerationID:        "gen-1",
		CollectorInstanceID: "ecr-collector",
		ObservedAt:          observedAt,
		SourceURI:           "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
	})
	if err != nil {
		t.Fatalf("NewReferrerEnvelope() error = %v", err)
	}
	warningFact, err := NewWarningEnvelope(WarningObservation{
		WarningCode:         WarningTagListTruncated,
		Message:             "truncated",
		Repository:          &repo,
		ScopeID:             claimScope,
		GenerationID:        "gen-1",
		CollectorInstanceID: "ecr-collector",
		ObservedAt:          observedAt,
		SourceURI:           "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
	})
	if err != nil {
		t.Fatalf("NewWarningEnvelope() error = %v", err)
	}

	for _, fact := range []struct {
		name string
		got  string
		repo any
	}{
		{"repository", repoFact.SourceRef.ScopeID, repoFact.Payload["repository_id"]},
		{"tag", tagFact.SourceRef.ScopeID, tagFact.Payload["repository_id"]},
		{"manifest", manifestFact.SourceRef.ScopeID, manifestFact.Payload["repository_id"]},
		{"index", indexFact.SourceRef.ScopeID, indexFact.Payload["repository_id"]},
		{"descriptor", descriptorFact.SourceRef.ScopeID, descriptorFact.Payload["repository_id"]},
		{"referrer", referrerFact.SourceRef.ScopeID, referrerFact.Payload["repository_id"]},
		{"warning", warningFact.SourceRef.ScopeID, warningFact.Payload["repository_id"]},
	} {
		if fact.got != claimScope {
			t.Fatalf("%s SourceRef.ScopeID = %q, want %q", fact.name, fact.got, claimScope)
		}
		if fact.repo != repoID {
			t.Fatalf("%s Payload[repository_id] = %#v, want %q", fact.name, fact.repo, repoID)
		}
	}
}

func TestWarningEnvelopeScopeOnlyUsesConcreteRegistryScope(t *testing.T) {
	t.Parallel()

	const claimScope = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com"
	fact, err := NewWarningEnvelope(WarningObservation{
		WarningKey:          WarningRepositoryListTruncated + ":" + claimScope,
		WarningCode:         WarningRepositoryListTruncated,
		Severity:            SeverityInfo,
		Message:             "repository list truncated",
		ScopeID:             claimScope,
		Provider:            ProviderECR,
		Registry:            "https://123456789012.dkr.ecr.us-east-1.amazonaws.com/",
		GenerationID:        "gen-1",
		CollectorInstanceID: "ecr-collector",
		ObservedAt:          time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		SourceURI:           "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
	})
	if err != nil {
		t.Fatalf("NewWarningEnvelope() error = %v", err)
	}
	if fact.SourceRef.ScopeID != claimScope {
		t.Fatalf("SourceRef.ScopeID = %q, want %q", fact.SourceRef.ScopeID, claimScope)
	}
	if got := fact.Payload["repository_id"]; got != claimScope {
		t.Fatalf("repository_id = %#v, want %q", got, claimScope)
	}
	if got := fact.Payload["provider"]; got != string(ProviderECR) {
		t.Fatalf("provider = %#v, want %q", got, ProviderECR)
	}
	if got := fact.Payload["registry"]; got != "123456789012.dkr.ecr.us-east-1.amazonaws.com" {
		t.Fatalf("registry = %#v, want normalized registry host", got)
	}
	if got := fact.Payload["warning_code"]; got != WarningRepositoryListTruncated {
		t.Fatalf("warning_code = %#v, want %q", got, WarningRepositoryListTruncated)
	}
}

func TestWarningEnvelopeFallsBackToPlaceholderWithoutRepositoryOrScope(t *testing.T) {
	t.Parallel()

	fact, err := NewWarningEnvelope(WarningObservation{
		WarningCode:         WarningRepositoryListTruncated,
		GenerationID:        "gen-1",
		CollectorInstanceID: "ecr-collector",
	})
	if err != nil {
		t.Fatalf("NewWarningEnvelope() error = %v", err)
	}
	if fact.SourceRef.ScopeID != "oci-registry://warnings" {
		t.Fatalf("SourceRef.ScopeID = %q, want placeholder", fact.SourceRef.ScopeID)
	}
	if got := fact.Payload["repository_id"]; got != "oci-registry://warnings" {
		t.Fatalf("repository_id = %#v, want placeholder", got)
	}
}
