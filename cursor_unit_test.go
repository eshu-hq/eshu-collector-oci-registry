// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/scopecursor"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

const unitHint = "oci-hint-1"

// unitResult is a clean complete result as completeResult builds it before
// the cursor decision: facts, a complete status, and the freshness hint.
func unitResult(state sdk.ResultState, facts []sdk.Fact, statuses []sdk.Status) sdk.Result {
	if statuses == nil {
		statuses = []sdk.Status{{Class: sdk.StatusComplete, FactCount: len(facts)}}
	}
	return sdk.Result{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		State:           state,
		Claim:           handlerClaim(),
		Generation: sdk.Generation{
			ID: handlerClaim().GenerationID, ObservedAt: parityObservedAt, FreshnessHint: unitHint,
		},
		Facts:    facts,
		Statuses: statuses,
	}
}

func unitFact(kind string, payload map[string]any) sdk.Fact {
	return sdk.Fact{Kind: kind, StableKey: kind, Payload: payload}
}

func matchingCursor(fingerprint string, fullAt time.Time) hostCursor {
	return hostCursor{found: true, state: scopecursor.State{
		CursorValue: unitHint,
		Metadata:    scopecursor.NewMetadata(fingerprint, cursorDigestVersion, fullAt, nil),
	}}
}

// TestApplyHostCursorEmitsUnconfirmedSentinelOnAnyDegradation proves the
// sentinel rule is strict: any warning fact (even an informational one), any
// warning or partial status, a partial state, or a missing hint emits the
// unconfirmed sentinel (hold=false, no metadata), never confirms unchanged,
// and never leaves a stale clean hint matching the stored cursor on the
// generation.
func TestApplyHostCursorEmitsUnconfirmedSentinelOnAnyDegradation(t *testing.T) {
	t.Parallel()

	repo := unitFact(oci.FactKindRepository, map[string]any{})
	infoWarning := unitFact(oci.FactKindWarning, map[string]any{"warning_code": oci.WarningComputedManifestDigest})
	now := parityObservedAt
	cursor := matchingCursor("fp", now.Add(-time.Hour))

	tests := []struct {
		name   string
		result sdk.Result
	}{
		{"informational warning fact", unitResult(sdk.ResultComplete, []sdk.Fact{repo, infoWarning}, nil)},
		{"tag list truncated fact", unitResult(sdk.ResultComplete, []sdk.Fact{
			repo,
			unitFact(oci.FactKindWarning, map[string]any{"warning_code": oci.WarningTagListTruncated}),
		}, nil)},
		{"repository list truncated fact", unitResult(sdk.ResultComplete, []sdk.Fact{
			repo,
			unitFact(oci.FactKindWarning, map[string]any{"warning_code": oci.WarningRepositoryListTruncated}),
		}, nil)},
		{"missing manifest digest fact", unitResult(sdk.ResultComplete, []sdk.Fact{
			repo,
			unitFact(oci.FactKindWarning, map[string]any{"warning_code": oci.WarningMissingManifestDigest}),
		}, nil)},
		{"warning status", unitResult(sdk.ResultComplete, []sdk.Fact{repo}, []sdk.Status{{Class: sdk.StatusWarning}})},
		{"warning count", unitResult(sdk.ResultComplete, []sdk.Fact{repo}, []sdk.Status{{Class: sdk.StatusComplete, WarningCount: 1}})},
		{"partial status flag", unitResult(sdk.ResultComplete, []sdk.Fact{repo}, []sdk.Status{{Class: sdk.StatusComplete, Partial: true}})},
		{"partial state", unitResult(sdk.ResultPartial, []sdk.Fact{repo}, []sdk.Status{{Class: sdk.StatusWarning, Partial: true}})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var log bytes.Buffer
			got, update := applyHostCursor(tt.result, cursor, "fp", now, &log)
			if !isUnconfirmedSentinel(update) {
				t.Fatalf("cursor = %+v, want unconfirmed sentinel %q", update, cursorUnconfirmedSentinel)
			}
			if got.State != tt.result.State || len(got.Facts) != len(tt.result.Facts) {
				t.Fatalf("degraded result changed: state=%q facts=%d", got.State, len(got.Facts))
			}
			if got.Generation.FreshnessHint == cursor.state.CursorValue {
				t.Fatalf("degraded result kept stale clean freshness_hint %q", got.Generation.FreshnessHint)
			}
			requireDecisions(t, log.String(), "advanced:unconfirmed")
		})
	}

	// A freshly computed degraded hint distinct from the stored clean cursor
	// is preserved as the degraded generation's own hint (never replaced with
	// the stale clean hint).
	distinctDegraded := unitResult(sdk.ResultPartial, []sdk.Fact{repo}, []sdk.Status{{Class: sdk.StatusWarning, Partial: true}})
	distinctDegraded.Generation.FreshnessHint = "oci-hint-degraded-2"
	var distinctLog bytes.Buffer
	gotDistinct, distinctUpdate := applyHostCursor(distinctDegraded, cursor, "fp", now, &distinctLog)
	if !isUnconfirmedSentinel(distinctUpdate) {
		t.Fatalf("distinct degraded cursor = %+v, want unconfirmed sentinel", distinctUpdate)
	}
	if gotDistinct.Generation.FreshnessHint != "oci-hint-degraded-2" {
		t.Fatalf("distinct degraded hint = %q, want %q", gotDistinct.Generation.FreshnessHint, "oci-hint-degraded-2")
	}

	noHint := unitResult(sdk.ResultComplete, []sdk.Fact{repo}, nil)
	noHint.Generation.FreshnessHint = ""
	var log bytes.Buffer
	gotNoHint, update := applyHostCursor(noHint, cursor, "fp", now, &log)
	if !isUnconfirmedSentinel(update) {
		t.Fatalf("empty hint cursor = %+v, want unconfirmed sentinel", update)
	}
	if gotNoHint.Generation.FreshnessHint != "" {
		t.Fatalf("empty hint became %q, want empty", gotNoHint.Generation.FreshnessHint)
	}
	requireDecisions(t, log.String(), "advanced:unconfirmed")
}

// TestApplyHostCursorNeverTouchesFailures proves retryable and terminal
// results pass through untouched with no cursor and no decision line.
func TestApplyHostCursorNeverTouchesFailures(t *testing.T) {
	t.Parallel()

	for _, state := range []sdk.ResultState{sdk.ResultRetryable, sdk.ResultTerminal} {
		var log bytes.Buffer
		in := unitResult(state, nil, []sdk.Status{{Class: sdk.StatusFailure, FailureClass: "x", RetryAfterSeconds: 1}})
		got, update := applyHostCursor(in, matchingCursor("fp", parityObservedAt), "fp", parityObservedAt, &log)
		if update != nil || got.State != state || log.Len() != 0 {
			t.Fatalf("%s: update=%+v state=%q log=%q, want untouched", state, update, got.State, log.String())
		}
	}
}

// TestApplyHostCursorCleanMatchPreservesCursor proves the clean match builds
// an unchanged result that carries the hint and no facts, and the cursor it
// returns is a copy: mutating it must not reach the stored state.
func TestApplyHostCursorCleanMatchPreservesCursor(t *testing.T) {
	t.Parallel()

	fullAt := parityObservedAt.Add(-time.Hour)
	cursor := matchingCursor("fp", fullAt)
	in := unitResult(sdk.ResultComplete, []sdk.Fact{unitFact(oci.FactKindRepository, map[string]any{})}, nil)
	var log bytes.Buffer
	got, update := applyHostCursor(in, cursor, "fp", parityObservedAt, &log)
	if got.State != sdk.ResultUnchanged || len(got.Facts) != 0 || got.Generation.FreshnessHint != unitHint {
		t.Fatalf("result = state %q facts %d hint %q, want unchanged/0/%s", got.State, len(got.Facts), got.Generation.FreshnessHint, unitHint)
	}
	if update == nil || update.CursorValue != unitHint || update.Metadata[scopecursor.MetaFullAt] != fullAt.Format(time.RFC3339) {
		t.Fatalf("cursor = %+v, want preserved value and full_at", update)
	}
	update.Metadata[scopecursor.MetaFullAt] = "mutated"
	if cursor.state.Metadata[scopecursor.MetaFullAt] != fullAt.Format(time.RFC3339) {
		t.Fatal("returned metadata aliases the stored cursor state")
	}
}

func fingerprintTarget() runtime.TargetConfig {
	return runtime.TargetConfig{
		Provider: oci.ProviderGHCR, Registry: "ghcr.io", BaseURL: "https://ghcr.io", Repository: "org/app",
		References: []string{"latest", "v1"}, TagLimit: 50, Visibility: oci.VisibilityPrivate,
		AuthMode: oci.AuthModeCredentialed, SourceURI: "https://ghcr.io/v2/org/app",
	}
}

func fingerprintOf(target runtime.TargetConfig) string {
	return cursorConfigFingerprint("instance-1", target, ResourceUse{MaxRecordsPerClaim: 100, MaxPayloadBytes: 1 << 20})
}

// TestConfigFingerprintIgnoresSecretsAndClaimNoise proves credentials and
// per-claim fencing never reach the fingerprint, so rotating a token does not
// invalidate the cursor and no secret can be recovered from it.
func TestConfigFingerprintIgnoresSecretsAndClaimNoise(t *testing.T) {
	t.Parallel()

	base := fingerprintOf(fingerprintTarget())
	if len(base) != 64 || base != fingerprintOf(fingerprintTarget()) {
		t.Fatalf("fingerprint %q must be a stable 64-char hex digest", base)
	}
	rotated := fingerprintTarget()
	rotated.Username, rotated.Password, rotated.BearerToken = "user", "hunter2", "ghp_secret"
	rotated.FencingToken = 99
	rotated.AssumeRole = nil
	if got := fingerprintOf(rotated); got != base {
		t.Fatalf("credentials or fencing changed the fingerprint: %q vs %q", got, base)
	}
	withExternalID := fingerprintTarget()
	withExternalID.AssumeRole = &runtime.AssumeRoleConfig{Mode: "role", RoleARN: "arn:aws:iam::1:role/r", ExternalID: "ext-1"}
	other := fingerprintTarget()
	other.AssumeRole = &runtime.AssumeRoleConfig{Mode: "role", RoleARN: "arn:aws:iam::1:role/r", ExternalID: "ext-2"}
	if fingerprintOf(withExternalID) != fingerprintOf(other) {
		t.Fatal("assume-role external ID must not enter the fingerprint")
	}
}

// TestConfigFingerprintCoversEffectiveConfig proves each non-secret knob that
// shapes the emitted facts changes the fingerprint.
func TestConfigFingerprintCoversEffectiveConfig(t *testing.T) {
	t.Parallel()

	base := fingerprintOf(fingerprintTarget())
	tests := map[string]func(*runtime.TargetConfig){
		"repository":     func(c *runtime.TargetConfig) { c.Repository = "org/other" },
		"registry":       func(c *runtime.TargetConfig) { c.Registry = "registry.example.com" },
		"base url":       func(c *runtime.TargetConfig) { c.BaseURL = "https://mirror.example.com" },
		"references":     func(c *runtime.TargetConfig) { c.References = []string{"latest"} },
		"tag limit":      func(c *runtime.TargetConfig) { c.TagLimit = 5 },
		"repository cap": func(c *runtime.TargetConfig) { c.RepositoryLimit = 7 },
		"discovery":      func(c *runtime.TargetConfig) { c.DiscoverRepositories = true },
		"visibility":     func(c *runtime.TargetConfig) { c.Visibility = oci.VisibilityPublic },
		"auth mode":      func(c *runtime.TargetConfig) { c.AuthMode = oci.AuthModeAnonymous },
		"source uri":     func(c *runtime.TargetConfig) { c.SourceURI = "https://ghcr.io/v2/org/other" },
		"tls ca":         func(c *runtime.TargetConfig) { c.TLS.CACertPath = "/etc/ca.pem" },
		"allow empty":    func(c *runtime.TargetConfig) { c.AllowEmptySuccessor = true },
		"scope override": func(c *runtime.TargetConfig) { c.ScopeIDOverride = "oci-registry://x/y" },
		"role arn": func(c *runtime.TargetConfig) {
			c.AssumeRole = &runtime.AssumeRoleConfig{Mode: "role", RoleARN: "arn:a"}
		},
		"provider region": func(c *runtime.TargetConfig) { c.Region = "us-east-1" },
	}
	for name, mutate := range tests {
		target := fingerprintTarget()
		mutate(&target)
		if fingerprintOf(target) == base {
			t.Errorf("%s did not change the fingerprint", name)
		}
	}
	if cursorConfigFingerprint("instance-2", fingerprintTarget(), ResourceUse{MaxRecordsPerClaim: 100, MaxPayloadBytes: 1 << 20}) == base {
		t.Error("collector instance id did not change the fingerprint")
	}
	if cursorConfigFingerprint("instance-1", fingerprintTarget(), ResourceUse{MaxRecordsPerClaim: 200, MaxPayloadBytes: 1 << 20}) == base {
		t.Error("record budget did not change the fingerprint")
	}
}

// TestConfigFingerprintStripsURLUserinfo proves credentials pasted into a URL
// are not hashed: two targets that differ only in userinfo share a fingerprint.
func TestConfigFingerprintStripsURLUserinfo(t *testing.T) {
	t.Parallel()

	a, b := fingerprintTarget(), fingerprintTarget()
	a.BaseURL = "https://alice:pw1@ghcr.io"
	b.BaseURL = "https://bob:pw2@ghcr.io"
	a.SourceURI = "https://alice:pw1@ghcr.io/v2/org/app"
	b.SourceURI = "https://bob:pw2@ghcr.io/v2/org/app"
	if fingerprintOf(a) != fingerprintOf(b) {
		t.Fatal("URL userinfo reached the fingerprint")
	}
}

// TestEmittedCursorCarriesNoURLsOrSecrets proves the emitted cursor holds
// only the hash, the version tag, and a timestamp: no URL, host, repository
// name, or credential value.
func TestEmittedCursorCarriesNoURLsOrSecrets(t *testing.T) {
	t.Parallel()

	run := runCursor(t, newCursorClient(), handlerTargetConfig(), parityObservedAt)
	encoded, err := json.Marshal(run.update)
	if err != nil {
		t.Fatalf("marshal cursor: %v", err)
	}
	for _, forbidden := range []string{"http", "registry-1.docker.io", "busybox", "token", "password", "secret"} {
		if strings.Contains(strings.ToLower(string(encoded)), forbidden) {
			t.Fatalf("cursor %s contains %q", encoded, forbidden)
		}
	}
	if len(run.update.Metadata) != 3 {
		t.Fatalf("metadata = %v, want exactly the three guard keys", run.update.Metadata)
	}
}
