// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/internal/scopecursor"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
	"github.com/eshu-hq/eshu-sdk/collector/transport"
)

// TestFirstClaimAdvancesCursorToFreshnessHint proves a claim with no stored
// cursor emits every fact and a cursor whose value is the generation's
// freshness hint, guarded by the config fingerprint and digest version.
func TestFirstClaimAdvancesCursorToFreshnessHint(t *testing.T) {
	t.Parallel()

	client := newCursorClient()
	client.referrers[cursorDigest('a')] = []oci.Descriptor{referrerOf('e')}
	run := runCursor(t, client, handlerTargetConfig(), parityObservedAt)

	if run.result.State != sdk.ResultComplete || len(run.result.Facts) == 0 {
		t.Fatalf("state=%q facts=%d, want complete with facts", run.result.State, len(run.result.Facts))
	}
	hint := run.result.Generation.FreshnessHint
	if hint == "" {
		t.Fatal("result carries no freshness hint")
	}
	if run.update == nil || run.update.Hold {
		t.Fatalf("cursor = %+v, want an advance", run.update)
	}
	if run.update.CursorValue != hint {
		t.Fatalf("cursor_value = %q, want the freshness hint %q", run.update.CursorValue, hint)
	}
	meta := run.update.Metadata
	if meta[scopecursor.MetaDigestVersion] != cursorDigestVersion {
		t.Fatalf("digest_version = %q, want %q", meta[scopecursor.MetaDigestVersion], cursorDigestVersion)
	}
	if got := meta[scopecursor.MetaConfigFingerprint]; len(got) != 64 {
		t.Fatalf("config_fingerprint = %q, want 64 hex chars", got)
	}
	if got := meta[scopecursor.MetaFullAt]; got != parityObservedAt.Format(time.RFC3339) {
		t.Fatalf("full_at = %q, want %q", got, parityObservedAt.Format(time.RFC3339))
	}
	if err := scopecursor.ValidateUpdate(run.update); err != nil {
		t.Fatalf("ValidateUpdate() = %v, want a wire-valid cursor", err)
	}
	requireDecisions(t, run.log, "miss")
}

// TestSecondClaimIsUnchangedWithZeroFacts proves an identical registry state
// short-circuits to ResultUnchanged: no facts, a progress status, the hint on
// the generation, and the cursor preserved with its original full_at.
func TestSecondClaimIsUnchangedWithZeroFacts(t *testing.T) {
	t.Parallel()

	client := newCursorClient()
	client.referrers[cursorDigest('a')] = []oci.Descriptor{referrerOf('e')}
	first := advanceCursor(t, client, parityObservedAt)
	later := parityObservedAt.Add(2 * time.Hour)
	second := runCursor(t, client, configWithCursor(first.update), later)

	if second.result.State != sdk.ResultUnchanged {
		t.Fatalf("state = %q, want unchanged", second.result.State)
	}
	if len(second.result.Facts) != 0 {
		t.Fatalf("facts = %d, want 0", len(second.result.Facts))
	}
	wantStatus := []sdk.Status{{Class: sdk.StatusProgress, FactCount: 0}}
	if len(second.result.Statuses) != 1 || second.result.Statuses[0] != wantStatus[0] {
		t.Fatalf("statuses = %+v, want %+v", second.result.Statuses, wantStatus)
	}
	if second.result.Generation.FreshnessHint != first.result.Generation.FreshnessHint {
		t.Fatalf("hint = %q, want %q", second.result.Generation.FreshnessHint, first.result.Generation.FreshnessHint)
	}
	if second.result.Generation.ID != handlerClaim().GenerationID || second.result.Claim.GenerationID != handlerClaim().GenerationID {
		t.Fatalf("unchanged result must echo the claim generation: %+v", second.result.Generation)
	}
	if second.update == nil || second.update.Hold || second.update.CursorValue != first.update.CursorValue {
		t.Fatalf("cursor = %+v, want the preserved cursor", second.update)
	}
	if !maps.Equal(second.update.Metadata, first.update.Metadata) {
		t.Fatalf("metadata = %v, want preserved %v (full_at must not move)", second.update.Metadata, first.update.Metadata)
	}
	if _, err := sdk.NewValidator(Contract()).ValidateResult(second.result); err != nil {
		t.Fatalf("ValidateResult(unchanged) error = %v", err)
	}
	if err := scopecursor.ValidateUpdate(second.update); err != nil {
		t.Fatalf("ValidateUpdate() = %v", err)
	}
	requireDecisions(t, second.log, "unchanged")
}

// TestRegistryChangesForceFullEmit proves every change the freshness hint
// covers breaks the match: a tag added, a tag deleted, a tag repointed at a
// new manifest digest, and a new referrer on an existing subject.
func TestRegistryChangesForceFullEmit(t *testing.T) {
	t.Parallel()

	base := newCursorClient()
	base.referrers[cursorDigest('a')] = []oci.Descriptor{referrerOf('e')}
	first := advanceCursor(t, base, parityObservedAt)
	later := parityObservedAt.Add(time.Hour)

	tests := []struct {
		name   string
		mutate func(*cursorClient)
	}{
		{"tag added", func(c *cursorClient) { c.tags["v2"] = cursorDigest('f') }},
		{"tag deleted", func(c *cursorClient) { delete(c.tags, "v1") }},
		{"tag repointed", func(c *cursorClient) { c.tags["latest"] = cursorDigest('9') }},
		{"referrer added", func(c *cursorClient) {
			c.referrers[cursorDigest('a')] = append(c.referrers[cursorDigest('a')], referrerOf('7'))
		}},
		{"referrer removed", func(c *cursorClient) { delete(c.referrers, cursorDigest('a')) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			changed := base.clone()
			tt.mutate(changed)
			run := runCursor(t, changed, configWithCursor(first.update), later)
			if run.result.State != sdk.ResultComplete || len(run.result.Facts) == 0 {
				t.Fatalf("state=%q facts=%d, want a full complete emit", run.result.State, len(run.result.Facts))
			}
			if run.update == nil || run.update.Hold {
				t.Fatalf("cursor = %+v, want an advance to the new digest", run.update)
			}
			if run.update.CursorValue == first.update.CursorValue {
				t.Fatal("cursor value did not move after a registry change")
			}
			if run.update.CursorValue != run.result.Generation.FreshnessHint {
				t.Fatalf("cursor_value = %q, want hint %q", run.update.CursorValue, run.result.Generation.FreshnessHint)
			}
			if got := run.update.Metadata[scopecursor.MetaFullAt]; got != later.Format(time.RFC3339) {
				t.Fatalf("full_at = %q, want refreshed to %q", got, later.Format(time.RFC3339))
			}
			requireDecisions(t, run.log, "advanced")
		})
	}
}

// TestGuardMismatchForcesFullEmit proves a stored cursor is never trusted
// when its config fingerprint or digest version no longer matches, or when
// the stored value is not the current hint.
func TestGuardMismatchForcesFullEmit(t *testing.T) {
	t.Parallel()

	client := newCursorClient()
	first := advanceCursor(t, client, parityObservedAt)
	later := parityObservedAt.Add(time.Hour)

	tests := []struct {
		name   string
		config func() map[string]any
		reason string
	}{
		{"config changed", func() map[string]any {
			config := configWithCursor(first.update)
			config["tag_limit"] = 11
			return config
		}, "miss:guard_mismatch"},
		{"fingerprint rewritten", func() map[string]any {
			stored := *first.update
			stored.Metadata = maps.Clone(first.update.Metadata)
			stored.Metadata[scopecursor.MetaConfigFingerprint] = strings.Repeat("0", 64)
			return configWithCursor(&stored)
		}, "miss:guard_mismatch"},
		{"digest version bumped", func() map[string]any {
			stored := *first.update
			stored.Metadata = maps.Clone(first.update.Metadata)
			stored.Metadata[scopecursor.MetaDigestVersion] = "oci-registry-cursor-v0"
			return configWithCursor(&stored)
		}, "miss:guard_mismatch"},
		{"guards missing", func() map[string]any {
			stored := *first.update
			stored.Metadata = nil
			return configWithCursor(&stored)
		}, "miss:guard_mismatch"},
		{"stored value differs", func() map[string]any {
			stored := *first.update
			stored.CursorValue = "stale-digest"
			return configWithCursor(&stored)
		}, "advanced"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			run := runCursor(t, client, tt.config(), later)
			if run.result.State != sdk.ResultComplete || len(run.result.Facts) == 0 {
				t.Fatalf("state=%q facts=%d, want a full complete emit", run.result.State, len(run.result.Facts))
			}
			if run.update == nil || run.update.Hold || run.update.CursorValue != run.result.Generation.FreshnessHint {
				t.Fatalf("cursor = %+v, want an advance to the current hint", run.update)
			}
			requireDecisions(t, run.log, tt.reason)
		})
	}
}

// TestBackstopAgeCapForcesFullEmit proves the 24h age cap: a matching cursor
// whose full_at is a day old is re-emitted in full and its full_at refreshed,
// while one just under the cap still short-circuits.
func TestBackstopAgeCapForcesFullEmit(t *testing.T) {
	t.Parallel()

	client := newCursorClient()
	first := advanceCursor(t, client, parityObservedAt)

	justUnder := runCursor(t, client, configWithCursor(first.update), parityObservedAt.Add(24*time.Hour-time.Second))
	if justUnder.result.State != sdk.ResultUnchanged {
		t.Fatalf("23h59m59s old cursor state = %q, want unchanged", justUnder.result.State)
	}

	now := parityObservedAt.Add(24 * time.Hour)
	run := runCursor(t, client, configWithCursor(first.update), now)
	if run.result.State != sdk.ResultComplete || len(run.result.Facts) == 0 {
		t.Fatalf("24h old cursor state=%q facts=%d, want a full complete emit", run.result.State, len(run.result.Facts))
	}
	if run.update == nil || run.update.Hold || run.update.CursorValue != first.update.CursorValue {
		t.Fatalf("cursor = %+v, want re-confirmed at the same value", run.update)
	}
	if got := run.update.Metadata[scopecursor.MetaFullAt]; got != now.Format(time.RFC3339) {
		t.Fatalf("full_at = %q, want refreshed to %q", got, now.Format(time.RFC3339))
	}
	requireDecisions(t, run.log, "backstop_forced")
}

// TestPartialAndDegradedEmitUnconfirmedSentinel proves a partial result and
// every degraded complete shape emit an explicit unconfirmed sentinel advance
// (hold=false, no metadata) instead of holding or confirming a prior clean
// digest, keep every fact, and never copy a stale clean freshness hint.
func TestPartialAndDegradedEmitUnconfirmedSentinel(t *testing.T) {
	t.Parallel()

	healthy := newCursorClient()
	first := advanceCursor(t, healthy, parityObservedAt)
	later := parityObservedAt.Add(time.Hour)

	noReferrersAPI := newCursorClient()
	noReferrersAPI.referrersErr = errors.New("referrers API not supported by this registry")
	truncatedTags := newCursorClient()
	truncatedTags.incomplete = true
	degradedComplete := newCursorClient()
	degradedComplete.blobErr = errors.New("config blob unavailable")

	tests := []struct {
		name      string
		client    *cursorClient
		config    map[string]any
		wantState sdk.ResultState
	}{
		{"partial unsupported referrers, no cursor", noReferrersAPI, handlerTargetConfig(), sdk.ResultPartial},
		{"partial unsupported referrers, stored cursor", noReferrersAPI, configWithCursor(first.update), sdk.ResultPartial},
		{"partial tag list truncation, no cursor", truncatedTags, handlerTargetConfig(), sdk.ResultPartial},
		{"partial tag list truncation, stored cursor", truncatedTags, configWithCursor(first.update), sdk.ResultPartial},
		{"degraded complete config blob warning, no cursor", degradedComplete, handlerTargetConfig(), sdk.ResultComplete},
		{"degraded complete config blob warning, stored cursor", degradedComplete, configWithCursor(first.update), sdk.ResultComplete},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			run := runCursor(t, tt.client, tt.config, later)
			if len(run.result.Facts) == 0 {
				t.Fatal("a degraded or partial result must keep every fact")
			}
			if run.result.State != tt.wantState {
				t.Fatalf("state = %q, want %q", run.result.State, tt.wantState)
			}
			if run.result.Generation.FreshnessHint == first.result.Generation.FreshnessHint {
				t.Fatalf("degraded/partial claim copied stale clean hint %q", run.result.Generation.FreshnessHint)
			}
			if !isUnconfirmedSentinel(run.update) {
				t.Fatalf("cursor = %+v, want unconfirmed sentinel %q", run.update, cursorUnconfirmedSentinel)
			}
			if err := scopecursor.ValidateUpdate(run.update); err != nil {
				t.Fatalf("ValidateUpdate(sentinel) = %v", err)
			}
			requireDecisions(t, run.log, "advanced:unconfirmed")
		})
	}
}

// TestFailuresNeverCarryACursor proves retryable and terminal results emit no
// cursor even when a valid host cursor was injected.
func TestFailuresNeverCarryACursor(t *testing.T) {
	t.Parallel()

	first := advanceCursor(t, newCursorClient(), parityObservedAt)
	later := parityObservedAt.Add(time.Hour)

	down := newCursorClient()
	down.pingErr = regfail.RegistryHTTPFailure("oci", "", "ping", 500, transport.HTTPError{
		Provider: "oci", StatusCode: 500, Message: "Internal Server Error", Operation: "ping",
	})
	badConfig := configWithCursor(first.update)
	badConfig["surprise_key"] = 1

	badConfigAbsent := handlerTargetConfig()
	badConfigAbsent["surprise_key"] = 1

	tests := []struct {
		name   string
		client *cursorClient
		config map[string]any
		state  sdk.ResultState
	}{
		{"retryable registry failure, stored cursor", down, configWithCursor(first.update), sdk.ResultRetryable},
		{"retryable registry failure, absent cursor", down, handlerTargetConfig(), sdk.ResultRetryable},
		{"terminal invalid config, stored cursor", newCursorClient(), badConfig, sdk.ResultTerminal},
		{"terminal invalid config, absent cursor", newCursorClient(), badConfigAbsent, sdk.ResultTerminal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			run := runCursor(t, tt.client, tt.config, later)
			if run.result.State != tt.state {
				t.Fatalf("state = %q, want %q (statuses %+v)", run.result.State, tt.state, run.result.Statuses)
			}
			if run.update != nil {
				t.Fatalf("cursor = %+v, want none on %s", run.update, tt.state)
			}
			if len(decisionTokens(run.log)) != 0 {
				t.Fatalf("failure logged a cursor decision: %q", run.log)
			}
		})
	}
}

// TestMalformedHostCursorFailsOpenToFullEmit proves an unusable injected
// cursor is a safe miss: one ignored_invalid line, then a normal full emit
// that advances the cursor.
func TestMalformedHostCursorFailsOpenToFullEmit(t *testing.T) {
	t.Parallel()

	client := newCursorClient()
	for name, value := range map[string]any{
		"not an object": "garbage",
		"unknown field": map[string]any{"cursor_value": "x", "surprise": true},
		"bad timestamp": map[string]any{"cursor_value": "x", "updated_at": "yesterday"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			config := handlerTargetConfig()
			config[scopecursor.HostConfigKey] = value
			run := runCursor(t, client, config, parityObservedAt)
			if run.result.State != sdk.ResultComplete || len(run.result.Facts) == 0 {
				t.Fatalf("state=%q facts=%d, want a full complete emit", run.result.State, len(run.result.Facts))
			}
			if run.update == nil || run.update.Hold || run.update.CursorValue != run.result.Generation.FreshnessHint {
				t.Fatalf("cursor = %+v, want an advance", run.update)
			}
			tokens := decisionTokens(run.log)
			if len(tokens) != 2 || !strings.HasPrefix(tokens[0], "ignored_invalid:") || tokens[1] != "miss" {
				t.Fatalf("decisions = %v, want ignored_invalid then miss", tokens)
			}
		})
	}
}

// TestValidHostCursorUnderTargetsEnvelope covers the {"targets":[...]}
// activation shape: the cursor sits at the top level next to the targets.
func TestValidHostCursorUnderTargetsEnvelope(t *testing.T) {
	t.Parallel()

	client := newCursorClient()
	first := runCursor(t, client, map[string]any{"targets": []any{handlerTargetConfig()}}, parityObservedAt)
	if first.update == nil || first.update.Hold {
		t.Fatalf("first cursor = %+v, want an advance", first.update)
	}
	config := map[string]any{"targets": []any{handlerTargetConfig()}, scopecursor.HostConfigKey: hostCursorFor(first.update)}
	second := runCursor(t, client, config, parityObservedAt.Add(time.Hour))
	if second.result.State != sdk.ResultUnchanged {
		t.Fatalf("state = %q, want unchanged under the envelope shape", second.result.State)
	}
}
