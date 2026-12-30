// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
	"github.com/eshu-hq/eshu-sdk/collector/scopecursor"
)

// The host-owned scope cursor is a Class B index digest
// here: the cursor value is the generation FreshnessHint the scan already
// computes over every (repository, tag, manifest digest) tuple, the emitted
// referrer identities, the warning outcomes, and the truncation flags. A
// clean complete claim whose hint equals a guard-matching, fresh cursor is
// reported unchanged with zero facts instead of re-emitting the snapshot.
// The scan itself still lists tags and reads manifests on every claim, so the
// saving is emission, transport, and commit cost, not registry reads.
//
// No HTTP If-None-Match validator is sent: the tag-list, manifest, and
// referrers calls in oci/distribution carry no conditional-request support,
// and the manifest digests the hint needs exist only after the manifest reads.

const (
	// cursorDigestVersion names the algorithm behind the cursor value. Bump
	// it whenever ociFreshnessHint, ociDiscoveryScanFreshnessHint, or the
	// emitted fact shape changes, so every stored cursor misses and forces a
	// full emit.
	cursorDigestVersion = "oci-registry-cursor-v1"
	// cursorUnconfirmedSentinel is emitted as cursor_value (with hold=false
	// and all other cursor fields empty) on every committed partial or
	// degraded complete result. Core Eshu overwrites
	// ingestion_scopes.active_generation_id on those commits, so emitting
	// hold=true would leave collector_scope_cursors pinned to a prior clean
	// digest and let a later recovery claim short-circuit to unchanged,
	// stranding the graph on the degraded generation. Writing this sentinel
	// overwrites any stored clean digest so the next clean claim emits in full.
	cursorUnconfirmedSentinel = "oci-registry-unconfirmed"
	// cursorBackstopMaxAge forces a full emit once the last full emission
	// recorded in full_at is at least this old, whatever the digest says.
	cursorBackstopMaxAge = 24 * time.Hour
)

// hostCursor is the host-injected cursor state for one claim. A malformed or
// oversized injection fails open: found is false and invalidReason names why,
// so the claim runs a full collection instead of failing terminal.
type hostCursor struct {
	state         scopecursor.State
	found         bool
	invalidReason string
}

// extractHostCursor strips host_scope_cursor from the request config and
// returns the remaining config for the strict decoder. The caller's map is
// never mutated.
func extractHostCursor(config map[string]any) (hostCursor, map[string]any) {
	state, found, stripped, invalidReason := scopecursor.ExtractFromConfig(config)
	return hostCursor{state: state, found: found, invalidReason: invalidReason}, stripped
}

// fingerprintInput is the fixed, ordered struct hashed into
// config_fingerprint. It carries the effective non-secret target shape only:
// never a username, password, bearer token, assume-role external ID, fencing
// token, or generation. URLs are hashed with their userinfo removed.
type fingerprintInput struct {
	CollectorInstanceID string   `json:"collector_instance_id"`
	Provider            string   `json:"provider"`
	Registry            string   `json:"registry"`
	BaseURL             string   `json:"base_url"`
	APIBaseURL          string   `json:"api_base_url"`
	RepositoryKey       string   `json:"repository_key"`
	Repository          string   `json:"repository"`
	Org                 string   `json:"org"`
	Region              string   `json:"region"`
	RegistryID          string   `json:"registry_id"`
	RegistryHost        string   `json:"registry_host"`
	ScopeIDOverride     string   `json:"scope_id_override"`
	AssumeRoleMode      string   `json:"assume_role_mode"`
	AssumeRoleARN       string   `json:"assume_role_arn"`
	References          []string `json:"references"`
	TagLimit            int      `json:"tag_limit"`
	RepositoryLimit     int      `json:"repository_limit"`
	Discover            bool     `json:"discover_repositories"`
	Visibility          string   `json:"visibility"`
	AuthMode            string   `json:"auth_mode"`
	SourceURI           string   `json:"source_uri"`
	AWSProfile          string   `json:"aws_profile"`
	TLSCACertPath       string   `json:"tls_ca_cert_path"`
	TLSInsecure         bool     `json:"tls_insecure_skip_verify"`
	AllowEmptySuccessor bool     `json:"allow_empty_successor"`
	MaxRecordsPerClaim  int      `json:"max_records_per_claim"`
	MaxPayloadBytes     int      `json:"max_payload_bytes"`
}

// cursorConfigFingerprint hashes the effective non-secret configuration that
// shapes one claim's emission into a SHA-256 hex string.
func cursorConfigFingerprint(collectorInstanceID string, target runtime.TargetConfig, limits ResourceUse) string {
	input := fingerprintInput{
		CollectorInstanceID: collectorInstanceID,
		Provider:            string(target.Provider),
		Registry:            target.Registry,
		BaseURL:             withoutUserinfo(target.BaseURL),
		APIBaseURL:          withoutUserinfo(target.APIBaseURL),
		RepositoryKey:       target.RepositoryKey,
		Repository:          target.Repository,
		Org:                 target.Org,
		Region:              target.Region,
		RegistryID:          target.RegistryID,
		RegistryHost:        target.RegistryHost,
		ScopeIDOverride:     target.ScopeIDOverride,
		References:          slices.Clone(target.References),
		TagLimit:            target.TagLimit,
		RepositoryLimit:     target.RepositoryLimit,
		Discover:            target.DiscoverRepositories,
		Visibility:          string(target.Visibility),
		AuthMode:            string(target.AuthMode),
		SourceURI:           withoutUserinfo(target.SourceURI),
		AWSProfile:          target.AWSProfile,
		TLSCACertPath:       target.TLS.CACertPath,
		TLSInsecure:         target.TLS.InsecureSkipVerify,
		AllowEmptySuccessor: target.AllowEmptySuccessor,
		MaxRecordsPerClaim:  limits.MaxRecordsPerClaim,
		MaxPayloadBytes:     limits.MaxPayloadBytes,
	}
	if target.AssumeRole != nil {
		input.AssumeRoleMode = target.AssumeRole.Mode
		input.AssumeRoleARN = target.AssumeRole.RoleARN
	}
	// A fixed struct of strings, ints, bools, and string slices always
	// marshals; the error branch only guards against a future field type.
	encoded, err := json.Marshal(input)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// withoutUserinfo drops any user:password part of a URL before it is hashed,
// so a credential pasted into a base URL never reaches the fingerprint. A
// value that is not a parseable absolute URL is hashed as is.
func withoutUserinfo(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User == nil {
		return raw
	}
	parsed.User = nil
	return parsed.String()
}

// applyHostCursor decides the cursor for one completed collection and, when a
// valid matching cursor confirms a clean complete result, replaces the result
// with an unchanged outcome. It writes one scope_cursor decision line per
// decided claim to log; a malformed injection is logged earlier, by the
// caller.
//
//   - retryable and terminal results never carry a cursor and emit no
//     scope_cursor decision line here.
//   - partial or degraded complete results (and results with an empty hint)
//     keep every fact, never copy a stale clean hint into
//     generation.freshness_hint, and emit an explicit unconfirmed sentinel
//     advance (cursor_value="oci-registry-unconfirmed", hold=false, empty
//     metadata) so any prior clean digest is overwritten instead of held.
//   - a stored unconfirmed sentinel never matches a subsequent claim as
//     unchanged (clean or degraded).
//   - a clean complete result whose hint equals a guard-matching cursor
//     younger than the backstop becomes unchanged with the cursor preserved.
//   - any other clean complete result emits in full and advances the cursor
//     to its hint with fresh guard metadata.
func applyHostCursor(result sdk.Result, cursor hostCursor, configFingerprint string, now time.Time, log io.Writer) (sdk.Result, *scopecursor.Update) {
	decided, update, decision, reason := decideHostCursor(result, cursor, configFingerprint, now)
	if decision != "" {
		writeLegacyCursorDecision(context.Background(), log, decision, reason)
	}
	return decided, update
}

func decideHostCursor(result sdk.Result, cursor hostCursor, configFingerprint string, now time.Time) (sdk.Result, *scopecursor.Update, scopecursor.Decision, string) {
	if result.State == sdk.ResultRetryable || result.State == sdk.ResultTerminal {
		return result, nil, "", ""
	}
	hint := result.Generation.FreshnessHint
	if degradedResult(result) || hint == "" || hint == cursorUnconfirmedSentinel {
		if (cursor.found && result.Generation.FreshnessHint == cursor.state.CursorValue) ||
			result.Generation.FreshnessHint == cursorUnconfirmedSentinel {
			result.Generation.FreshnessHint = ""
		}
		return result, &scopecursor.Update{CursorValue: cursorUnconfirmedSentinel}, scopecursor.DecisionAdvanced, "unconfirmed"
	}
	decision, reason := scopecursor.DecisionAdvanced, ""
	switch {
	case !cursor.found:
		decision = scopecursor.DecisionMiss
	case cursor.state.CursorValue == cursorUnconfirmedSentinel:
		decision, reason = scopecursor.DecisionMiss, "unconfirmed"
	case !scopecursor.GuardMatch(cursor.state, configFingerprint, cursorDigestVersion):
		decision, reason = scopecursor.DecisionMiss, "guard_mismatch"
	case scopecursor.BackstopDue(cursor.state, now, cursorBackstopMaxAge):
		decision = scopecursor.DecisionBackstopForced
	case cursor.state.CursorValue == hint:
		return unchangedResult(result), &scopecursor.Update{
			CursorValue: cursor.state.CursorValue,
			Metadata:    maps.Clone(cursor.state.Metadata),
		}, scopecursor.DecisionUnchanged, ""
	}
	return result, &scopecursor.Update{
		CursorValue: hint,
		Metadata:    scopecursor.NewMetadata(configFingerprint, cursorDigestVersion, now, nil),
	}, decision, reason
}

func writeLegacyCursorDecision(ctx context.Context, w io.Writer, decision scopecursor.Decision, reason string) {
	if w == nil {
		return
	}
	closedReason := closedCursorLogReason(reason)
	if closedReason == "" ||
		closedReason == scopecursor.InvalidReasonNotObject ||
		closedReason == scopecursor.InvalidReasonDecodeFailed ||
		closedReason == scopecursor.InvalidReasonBoundsExceeded ||
		closedReason == scopecursor.InvalidReasonInvalidTime ||
		closedReason == scopecursor.InvalidReasonInvalidMetadata {
		scopecursor.LogDecisionContext(ctx, slog.New(slog.NewJSONHandler(w, nil)), decision, closedReason)
		return
	}
	record := struct {
		Event          string `json:"event"`
		CursorDecision string `json:"cursor_decision"`
		Reason         string `json:"reason,omitempty"`
	}{
		Event:          "scope_cursor",
		CursorDecision: closedCursorDecision(decision),
		Reason:         closedReason,
	}
	_ = json.NewEncoder(w).Encode(record)
}

// unchangedResult is the zero-fact outcome that reports the claimed scope is
// identical to the stored cursor. It echoes the claim and generation and
// carries the hint so the host sees the digest it confirmed.
func unchangedResult(full sdk.Result) sdk.Result {
	return sdk.Result{
		ProtocolVersion: full.ProtocolVersion,
		State:           sdk.ResultUnchanged,
		Claim:           full.Claim,
		Generation: sdk.Generation{
			ID:            full.Generation.ID,
			ObservedAt:    full.Generation.ObservedAt,
			FreshnessHint: full.Generation.FreshnessHint,
		},
		Statuses: []sdk.Status{{Class: sdk.StatusProgress, FactCount: 0}},
	}
}

// degradedResult reports whether a result is anything short of a clean, full
// complete collection: a non-complete state, any warning or failure status,
// any partial flag or warning count, or any in-band warning fact. The
// freshness hint covers warnings, so an unchanged match could otherwise
// confirm a scan whose coverage was degraded both times.
func degradedResult(result sdk.Result) bool {
	if result.State != sdk.ResultComplete {
		return true
	}
	for _, status := range result.Statuses {
		if status.Class == sdk.StatusWarning || status.Class == sdk.StatusFailure || status.Partial || status.WarningCount > 0 {
			return true
		}
	}
	for _, fact := range result.Facts {
		if fact.Kind == oci.FactKindWarning {
			return true
		}
	}
	return false
}
