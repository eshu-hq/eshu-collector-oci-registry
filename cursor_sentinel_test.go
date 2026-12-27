// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/scopecursor"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

const wantSentinelWireJSON = `{"cursor_value":"oci-registry-unconfirmed"}`

// TestRecoveryAfterDegradedOrPartialEmitsFullCleanSnapshot is the regression
// proof for the stale-cursor sentinel ruling:
//
//	Claim 1: clean(A) advances stored cursor to digest(A)
//	Claim 2: degraded or partial(B) commits B and advances stored cursor to
//	         oci-registry-unconfirmed (hold=false, no metadata) instead of
//	         holding digest(A), without copying stale digest(A) into
//	         generation.freshness_hint
//	Claim 3: clean(A) recovers -> MUST commit A in full and NOT emit
//	         ResultUnchanged (would wrongly return ResultUnchanged if Claim 2
//	         emitted Hold())
//	Claim 4: clean(A) again -> now confirms ResultUnchanged with zero facts.
func TestRecoveryAfterDegradedOrPartialEmitsFullCleanSnapshot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		degrade   func() *cursorClient
		wantState sdk.ResultState
	}{
		{
			name: "partial unsupported referrers API",
			degrade: func() *cursorClient {
				c := newCursorClient()
				c.referrersErr = errors.New("referrers API not supported by this registry")
				return c
			},
			wantState: sdk.ResultPartial,
		},
		{
			name: "partial tag list truncation",
			degrade: func() *cursorClient {
				c := newCursorClient()
				c.incomplete = true
				return c
			},
			wantState: sdk.ResultPartial,
		},
		{
			name: "degraded complete with config blob warning",
			degrade: func() *cursorClient {
				c := newCursorClient()
				c.blobErr = errors.New("config blob unavailable")
				return c
			},
			wantState: sdk.ResultComplete,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			healthy := newCursorClient()
			t1 := parityObservedAt
			t2 := t1.Add(time.Hour)
			t3 := t1.Add(2 * time.Hour)
			t4 := t1.Add(3 * time.Hour)

			// Claim 1: clean(A) advances cursor to digest(A).
			claim1 := advanceCursor(t, healthy, t1)
			stored := simulateHostCursorUpdate(nil, claim1.update)

			// Claim 2: degraded/partial(B) overwrites cursor with the
			// unconfirmed sentinel rather than holding digest(A).
			claim2 := runCursor(t, tt.degrade(), configWithCursor(stored), t2)
			if claim2.result.State != tt.wantState {
				t.Fatalf("claim2 state = %q, want %q", claim2.result.State, tt.wantState)
			}
			if len(claim2.result.Facts) == 0 {
				t.Fatal("claim2 must emit all facts")
			}
			if claim2.result.Generation.FreshnessHint == claim1.result.Generation.FreshnessHint {
				t.Fatalf("claim2 copied stale clean freshness_hint %q", claim2.result.Generation.FreshnessHint)
			}
			if !isUnconfirmedSentinel(claim2.update) {
				t.Errorf("claim2 cursor = %+v, want unconfirmed sentinel %q", claim2.update, cursorUnconfirmedSentinel)
			}
			rawCursor, err := json.Marshal(claim2.update)
			if err != nil {
				t.Fatalf("marshal sentinel cursor: %v", err)
			}
			if string(rawCursor) != wantSentinelWireJSON {
				t.Errorf("sentinel wire JSON = %s, want %s", rawCursor, wantSentinelWireJSON)
			}
			if err := scopecursor.ValidateUpdate(claim2.update); err != nil {
				t.Errorf("ValidateUpdate(sentinel) = %v", err)
			}
			if got := decisionTokens(claim2.log); len(got) != 1 || got[0] != "advanced:unconfirmed" {
				t.Errorf("claim2 decisions = %v, want [advanced:unconfirmed]", got)
			}
			stored = simulateHostCursorUpdate(stored, claim2.update)

			// Claim 3: clean(A) recovers and MUST commit A in full (never unchanged).
			claim3 := runCursor(t, healthy, configWithCursor(stored), t3)
			if claim3.result.State != sdk.ResultComplete || len(claim3.result.Facts) != len(claim1.result.Facts) {
				t.Fatalf("claim3 state=%q facts=%d, want complete with %d facts (must not short-circuit to unchanged)",
					claim3.result.State, len(claim3.result.Facts), len(claim1.result.Facts))
			}
			if claim3.update == nil || claim3.update.Hold || claim3.update.CursorValue != claim1.result.Generation.FreshnessHint {
				t.Fatalf("claim3 cursor = %+v, want advance back to %q", claim3.update, claim1.result.Generation.FreshnessHint)
			}
			if got := claim3.update.Metadata[scopecursor.MetaFullAt]; got != t3.Format(time.RFC3339) {
				t.Fatalf("claim3 full_at = %q, want %q", got, t3.Format(time.RFC3339))
			}
			requireDecisions(t, claim3.log, "miss:unconfirmed")
			stored = simulateHostCursorUpdate(stored, claim3.update)

			// Claim 4: clean(A) again now short-circuits cleanly to ResultUnchanged.
			claim4 := runCursor(t, healthy, configWithCursor(stored), t4)
			if claim4.result.State != sdk.ResultUnchanged || len(claim4.result.Facts) != 0 {
				t.Fatalf("claim4 state=%q facts=%d, want unchanged with 0 facts", claim4.result.State, len(claim4.result.Facts))
			}
			requireDecisions(t, claim4.log, "unchanged")
		})
	}
}

// TestStoredSentinelNeverMatchesUnchanged proves that a stored unconfirmed
// sentinel can never confirm a subsequent claim as ResultUnchanged: neither
// when the next claim is also degraded, nor when forged guard metadata is
// attached, nor if a freshness hint ever collides with the sentinel string.
func TestStoredSentinelNeverMatchesUnchanged(t *testing.T) {
	t.Parallel()

	now := parityObservedAt
	degradedClient := newCursorClient()
	degradedClient.referrersErr = errors.New("referrers API not supported by this registry")

	// Degraded(B) followed by Degraded(B) with stored sentinel never returns unchanged.
	first := runCursor(t, degradedClient, handlerTargetConfig(), now)
	if !isUnconfirmedSentinel(first.update) {
		t.Fatalf("first degraded cursor = %+v, want unconfirmed sentinel", first.update)
	}
	second := runCursor(t, degradedClient, configWithCursor(first.update), now.Add(time.Hour))
	if second.result.State == sdk.ResultUnchanged || len(second.result.Facts) == 0 {
		t.Fatalf("second degraded state=%q facts=%d, want full degraded emit", second.result.State, len(second.result.Facts))
	}
	if !isUnconfirmedSentinel(second.update) {
		t.Fatalf("second degraded cursor = %+v, want unconfirmed sentinel", second.update)
	}

	// Unit-level defense in depth: even with forged matching guard metadata and
	// a colliding freshness hint, the stored sentinel never matches unchanged
	// and never leaks into generation.freshness_hint.
	forgedSentinel := hostCursor{found: true, state: scopecursor.State{
		CursorValue: cursorUnconfirmedSentinel,
		Metadata:    scopecursor.NewMetadata("fp", cursorDigestVersion, now.Add(-time.Minute), nil),
	}}
	repo := unitFact(oci.FactKindRepository, map[string]any{})

	t.Run("clean claim with forged sentinel metadata", func(t *testing.T) {
		t.Parallel()
		var log bytes.Buffer
		in := unitResult(sdk.ResultComplete, []sdk.Fact{repo}, nil)
		got, update := applyHostCursor(in, forgedSentinel, "fp", now, &log)
		if got.State != sdk.ResultComplete || len(got.Facts) != 1 {
			t.Fatalf("state=%q facts=%d, want complete with 1 fact", got.State, len(got.Facts))
		}
		if update == nil || update.Hold || update.CursorValue != unitHint {
			t.Fatalf("cursor = %+v, want advance to %q", update, unitHint)
		}
		requireDecisions(t, log.String(), "miss:unconfirmed")
	})

	t.Run("hint colliding with sentinel never matches unchanged", func(t *testing.T) {
		t.Parallel()
		var log bytes.Buffer
		in := unitResult(sdk.ResultComplete, []sdk.Fact{repo}, nil)
		in.Generation.FreshnessHint = cursorUnconfirmedSentinel
		got, update := applyHostCursor(in, forgedSentinel, "fp", now, &log)
		if got.State != sdk.ResultComplete || len(got.Facts) != 1 {
			t.Fatalf("state=%q facts=%d, want complete with 1 fact", got.State, len(got.Facts))
		}
		if got.Generation.FreshnessHint != "" {
			t.Fatalf("freshness_hint = %q, want empty (sentinel must not leak)", got.Generation.FreshnessHint)
		}
		if !isUnconfirmedSentinel(update) {
			t.Fatalf("cursor = %+v, want unconfirmed sentinel", update)
		}
		requireDecisions(t, log.String(), "advanced:unconfirmed")
	})
}
