// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"errors"
	"log/slog"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

// Manifest failure classes carried in per-reference warning messages and
// logs. Registry HTTP and transport failures use their regfail class.
const (
	manifestFailureTooLarge    = "response_too_large"
	manifestFailureUnparseable = "manifest_unparseable"
	manifestFailureUnknown     = "manifest_unreadable"
)

// fatalScanError reports whether a manifest failure must abort the
// repository scan instead of becoming a scoped warning: cancellation, an
// expired scan deadline, a digest integrity failure, or a transient registry failure (transport, 408,
// 429, 5xx) that Next retries next cycle for the whole target. Retrying the
// whole target keeps a passing outage from publishing a generation that is
// missing most of its tags.
func fatalScanError(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// Content that does not match its digest fails the scan closed, as the
	// private ECR digest canonicalization has always done.
	if errors.Is(err, distribution.ErrDigestIntegrity) {
		return true
	}
	return isSkippableTransientError(ctx, err)
}

// manifestFailureClass names a deterministic manifest failure with a bounded
// class that never carries registry hosts, paths, or credentials.
func manifestFailureClass(err error) string {
	var failure regfail.RegistryFailure
	switch {
	case errors.Is(err, distribution.ErrResponseTooLarge):
		return manifestFailureTooLarge
	case errors.Is(err, errManifestUnparseable):
		return manifestFailureUnparseable
	case errors.As(err, &failure) && failure.FailureClass() != "":
		return failure.FailureClass()
	default:
		return manifestFailureUnknown
	}
}

func (s *Source) logManifestFailure(ctx context.Context, target TargetConfig, kind, class string) {
	if s.Logger == nil {
		return
	}
	s.Logger.WarnContext(
		ctx, "OCI manifest unavailable; emitted a scoped warning and continued the repository scan",
		slog.String("phase", "discovery"),
		slog.String("provider", string(target.Provider)),
		slog.String("manifest_kind", kind),
		slog.String("failure_class", class),
	)
}

// logScanBounds reports bounded collection that the closed schema-v1 warning
// vocabulary has no code for: index children left unfetched by the depth or
// fetch bounds (their index selector still reaches platform_manifests), and
// referrer lists cut short by pagination bounds.
func (s *Source) logScanBounds(ctx context.Context, target TargetConfig, scan *manifestScan) {
	if s.Logger == nil || (scan.childrenSkipped == 0 && scan.referrersTruncated == 0) {
		return
	}
	s.Logger.WarnContext(
		ctx, "OCI registry scan hit a bounded collection window",
		slog.String("phase", "discovery"),
		slog.String("provider", string(target.Provider)),
		slog.Int("child_manifests_fetched", scan.childFetches),
		slog.Int("child_manifests_skipped", scan.childrenSkipped),
		slog.Int("referrer_lists_truncated", scan.referrersTruncated),
	)
}
