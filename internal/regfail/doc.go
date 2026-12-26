// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

// Package regfail classifies registry failures into the shared terminal and
// retryable classes the host status surfaces read.
//
// COPIED CODE: this package is a copy of the registry failure helpers in
// go/internal/collector/failure.go (eshu-hq/eshu), which is not importable
// from a standalone collector. Failure classes must match core exactly so
// host status surfaces stay consistent. Replace this package with a published
// eshu-sdk helper when one exists.
package regfail
