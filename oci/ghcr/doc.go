// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

// Package ghcr adapts GitHub Container Registry repositories and organization
// container-package discovery to Eshu's provider-neutral OCI registry contract.
//
// GHCR uses ghcr.io for both image references and Distribution calls, with a
// repository-scoped token endpoint for public, basic-auth, and bearer-token
// pulls, and the GitHub Packages REST API for paginated organization discovery.
// This package keeps that auth and discovery shape outside the shared fact
// builders.
package ghcr
