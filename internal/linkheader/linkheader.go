// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

// Package linkheader splits RFC 8288 HTTP Link headers into individual link
// entries while honoring angle-bracketed URI references and quoted parameters.
package linkheader

import "strings"

// Split partitions an HTTP Link header value on top-level commas outside angle
// brackets and double-quoted strings. It returns false when quotes, angle
// brackets, escapes, or comma-separated entries are malformed.
func Split(value string) ([]string, bool) {
	var links []string
	start := 0
	inAngle := false
	inQuote := false
	escaped := false
	for index, character := range value {
		switch {
		case escaped:
			escaped = false
		case character == '\\' && inQuote:
			escaped = true
		case character == '"' && !inAngle:
			inQuote = !inQuote
		case character == '<' && !inQuote:
			if inAngle {
				return nil, false
			}
			inAngle = true
		case character == '>' && !inQuote:
			if !inAngle {
				return nil, false
			}
			inAngle = false
		case character == ',' && !inAngle && !inQuote:
			link := strings.TrimSpace(value[start:index])
			if link == "" {
				return nil, false
			}
			links = append(links, link)
			start = index + 1
		}
	}
	if inAngle || inQuote || escaped {
		return nil, false
	}
	last := strings.TrimSpace(value[start:])
	if last == "" {
		return nil, false
	}
	return append(links, last), true
}
