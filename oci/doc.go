// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

// Package oci normalizes OCI container registry evidence before it enters
// the emitted SDK fact.
//
// The package belongs to the collector boundary for the oci_registry collector
// family. It owns repository and digest identity normalization plus
// reported-confidence fact builders for repositories, mutable tag
// observations, manifests, image indexes, descriptors, referrers, and
// warnings. Manifest facts may carry redacted image config provenance labels
// when the runtime can fetch the config blob within its bounded scan limits,
// and manifest and index facts carry the factschema multi-arch and provenance
// fields (annotations, subject, platform, created, base image, source
// repository and revision, and platform_manifests on an index) resolved by
// ResolveImageProvenance from the ociregistryv1.ProvenanceAnnotationKeys.
// Builders validate boundary fields, keep tag evidence separate from digest
// identity, and redact unknown annotations, labels, or credential-bearing
// URLs.
//
// Provider adapters for Docker Hub, GHCR, ECR, JFrog, Harbor, Google Artifact
// Registry, and Azure Container Registry live in subpackages. The runtime
// package calls those clients to produce scan results. This root package does
// not call live registries, materialize graph truth, or answer queries.
package oci
