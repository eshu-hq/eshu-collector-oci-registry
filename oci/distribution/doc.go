// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

// Package distribution contains the OCI Distribution HTTP client used by
// provider adapters.
//
// The package implements bounded calls for the registry API surface the
// collector needs: slash-preserving ping/challenge validation,
// repository-scoped token requests, bounded Link-aware tag listing with
// explicit completeness, manifest or index retrieval, and referrer listing
// with repository paths escaped one segment at a time. Tag and referrer
// continuations stay on the original registry origin and exact endpoint path;
// unsafe, cyclic, non-progressing, or oversized pagination returns bounded
// incomplete truth (TagListResponse.Complete false, ReferrersResponse.Truncated
// true). Manifest and referrer bodies are read under explicit limits and
// exceed them with ErrResponseTooLarge. A Referrers API 404 falls back to the
// OCI 1.0 "<alg>-<hex>" referrers tag. A 401 from the registry host with a
// Bearer WWW-Authenticate challenge mints a repository-scoped token from the
// challenge realm (never over plain HTTP for an HTTPS registry) and retries
// the request once; a redirect target's challenge is ignored. The configured
// credentials go only to a realm on the registry host, a realm on another host
// is asked anonymously, and token responses are read under a byte limit.
// ErrDigestIntegrity marks manifest content that does not match its digest.
// The package does not know about ECR, JFrog, Docker Hub, GHCR, or any
// provider-specific repository discovery contract; provider packages build
// base URLs and credentials, then delegate OCI wire calls here.
package distribution
