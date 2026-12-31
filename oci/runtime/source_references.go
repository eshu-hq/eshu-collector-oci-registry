// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

func deduplicateReferences(raw []string) []string {
	references := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, ref := range raw {
		trimmed := strings.TrimSpace(ref)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		references = append(references, trimmed)
	}
	return references
}

func tagListTruncationWarningMessage(fallbackReason string) string {
	const base = "repository tag list exceeded the configured bounded collection window"
	if trimmed := strings.TrimSpace(fallbackReason); trimmed != "" {
		return base + " (" + trimmed + ")"
	}
	return base
}

func (s *Source) listReferences(
	ctx context.Context,
	client RegistryClient,
	target TargetConfig,
) ([]string, bool, string, error) {
	if len(target.References) > 0 {
		return deduplicateReferences(target.References), false, "", nil
	}
	response, err := client.ListTags(ctx, target.Repository, target.TagLimit)
	if err != nil {
		return nil, false, "", fmt.Errorf("list OCI registry tags: %w", err)
	}
	tags := make([]string, 0, len(response.Tags))
	for _, tag := range response.Tags {
		trimmed := strings.TrimSpace(tag)
		if trimmed != "" {
			tags = append(tags, trimmed)
		}
	}
	slices.Sort(tags)
	tags = slices.Compact(tags)
	truncated := !response.Complete || len(tags) > target.TagLimit
	if len(tags) > target.TagLimit {
		tags = tags[:target.TagLimit]
	}
	return tags, truncated, strings.TrimSpace(response.FallbackReason), nil
}
