// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package oci

import (
	"testing"
	"time"

	stableid "github.com/eshu-hq/eshu-sdk/factschema/identity"
)

// sdkGoldenDigests were produced by the in-tree facts.StableID in eshu-hq/eshu
// (origin/main ce050339cf). The ids are persisted graph identity: a mismatch
// means the shared identity.StableID no longer keys facts the way the in-tree
// collector does, which would re-key evidence at cutover.
var sdkGoldenDigests = map[string]string{
	"record":       "19bec387809f7309be9954f200f78fca1d0e5856c4adf794d449a20f8689a036",
	"transition":   "7ceaf0d4bcdd520700500799a549980b4f7379c28026e3e83b13e9fbfccb68b9",
	"html_unicode": "c88892df272f6b291f957f64e437500a266d041ff6118fbf19775c6a8201cac1",
	"nested":       "d7fe222547234a7315b96f917d29bc4274ade81867d4522914c8063c79c254c5",
	"time_value":   "71424113a073f8ab6adf9fc92f1864b97457ee6af84cfa2697b25ada4e2103f1",
	"empty":        "c879d9fc6684c7042e1f18f40581da87611cdf955f8a7a288f5f36615eab68d5",
	"nil_identity": "0c9ef4afc44774d721e654731d87734dc698e5567172632a6712702cce28b10e",
}

type sdkGoldenInput struct {
	factType string
	identity map[string]any
}

func sdkGoldenInputs() map[string]sdkGoldenInput {
	at := time.Date(2026, 10, 1, 12, 30, 45, 123456789, time.FixedZone("x", 3600*5))
	return map[string]sdkGoldenInput{
		"record": {"work_item.record", map[string]any{
			"provider": "jira_cloud", "scope_id": "jira-scope", "issue_id": "10001", "issue_key": "ESHU-1",
		}},
		"transition": {"work_item.transition", map[string]any{
			"provider": "jira_cloud", "scope_id": "jira-scope", "issue_id": "10001", "changelog_id": "555", "field": "status",
		}},
		"html_unicode": {"WorkItemFact", map[string]any{
			"a": "<b>&amp;</b>", "u": "café ☃ \U0001F600", "ctl": "line\nbreak\ttab",
		}},
		"nested": {"jira.collection.freshness", map[string]any{
			"envelopes": []string{"b", "a"}, "issue_limit": 50, "search_truncated": true, "since": "2026-10-01T00:00:00Z",
			"n": map[string]any{"k": []any{1, "x", map[string]any{"z": false}}},
		}},
		"time_value":   {"T", map[string]any{"at": at, "list": []any{at}}},
		"empty":        {"", map[string]any{}},
		"nil_identity": {"N", nil},
	}
}

// TestSharedStableIDMatchesInTreeDigests pins identity.StableID, which every
// fact envelope here keys through, to the in-tree digests.
func TestSharedStableIDMatchesInTreeDigests(t *testing.T) {
	t.Parallel()

	inputs := sdkGoldenInputs()
	if len(inputs) != len(sdkGoldenDigests) {
		t.Fatalf("%d inputs for %d digests", len(inputs), len(sdkGoldenDigests))
	}
	for name, want := range sdkGoldenDigests {
		input, ok := inputs[name]
		if !ok {
			t.Fatalf("digest %q has no input", name)
		}
		if got := stableid.StableID(input.factType, input.identity); got != want {
			t.Errorf("%s: StableID() = %s, want %s", name, got, want)
		}
	}
}

// TestSharedStableIDNormalizesTimeZonesAndFactType proves equal instants in
// different zones share an id and the fact type is part of the identity.
func TestSharedStableIDNormalizesTimeZonesAndFactType(t *testing.T) {
	t.Parallel()

	local := map[string]any{"at": time.Date(2026, 10, 1, 17, 0, 0, 0, time.FixedZone("x", 5*3600)), "k": "v"}
	utc := map[string]any{"k": "v", "at": time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)}
	if stableid.StableID("T", local) != stableid.StableID("T", utc) {
		t.Fatal("equal instants in different zones must share a stable id")
	}
	if stableid.StableID("T", utc) == stableid.StableID("U", utc) {
		t.Fatal("fact type must be part of the identity")
	}
}
