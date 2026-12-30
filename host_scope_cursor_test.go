// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/eshu-hq/eshu-sdk/collector"
	"github.com/eshu-hq/eshu-sdk/collector/scopecursor"
)

// validHostScopeCursor is a well-formed host_scope_cursor value as the host
// injects it on a cursor hit.
func validHostScopeCursor() map[string]any {
	return map[string]any{
		"cursor_value": "sha256:feedface",
		"etag":         `"abc"`,
		"serial":       "42",
		"watermark_at": "2026-12-01T00:00:00Z",
		"metadata":     map[string]any{"config_fingerprint": "fp", "digest_version": "1"},
		"cas_version":  3,
		"updated_at":   "2026-12-01T00:00:01Z",
	}
}

// cursorOutput is the exact stdout-bound JSON for one Handle call.
func cursorOutput(t *testing.T, config map[string]any) ([]byte, string) {
	t.Helper()
	var log bytes.Buffer
	handler := handlerWith(fullHandlerClient(t))
	handler.Log = &log
	// handlerClaim uses time.Now; pin the deadline so runs are comparable.
	claim := handlerClaim()
	claim.Deadline = parityObservedAt.Add(time.Hour)
	result, err := handler.Handle(context.Background(), Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           claim,
		Contract:        Contract(),
		Config:          config,
	})
	if err != nil {
		t.Fatalf("Handle() error = %v, want none", err)
	}
	if result.State != sdk.ResultComplete {
		t.Fatalf("State = %q, want complete", result.State)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	return encoded, log.String()
}

func withHostScopeCursor(value any) map[string]any {
	config := handlerTargetConfig()
	config[scopecursor.HostConfigKey] = value
	return config
}

// TestHandleToleratesValidHostScopeCursorByteIdentical proves a valid
// injected cursor is stripped before strict decoding and, when its guards do
// not match, changes nothing about the emitted result. Handle returns only
// the SDK result; the cursor update travels through HandleWithCursor.
func TestHandleToleratesValidHostScopeCursorByteIdentical(t *testing.T) {
	t.Parallel()

	cursor := validHostScopeCursor()
	if _, found, _, reason := scopecursor.ExtractFromConfig(withHostScopeCursor(cursor)); !found || reason != "" {
		t.Fatalf("fixture cursor must be valid, found=%v reason=%q", found, reason)
	}
	want, wantLog := cursorOutput(t, handlerTargetConfig())
	config := withHostScopeCursor(cursor)
	snapshot := maps.Clone(config)
	got, gotLog := cursorOutput(t, config)

	if !bytes.Equal(got, want) {
		t.Fatalf("output with valid host_scope_cursor differs from output without it\n got: %s\nwant: %s", got, want)
	}
	if strings.Contains(string(got), `"cursor"`) {
		t.Fatalf("the SDK result must not embed a cursor field: %s", got)
	}
	// The fixture guards ("fp"/"1") do not match this config, so the claim is
	// a guard-mismatch miss rather than the no-cursor miss.
	if want := []string{"miss:guard_mismatch"}; !slices.Equal(decisionTokens(gotLog), want) {
		t.Fatalf("decisions with valid cursor = %v, want %v", decisionTokens(gotLog), want)
	}
	if want := []string{"miss"}; !slices.Equal(decisionTokens(wantLog), want) {
		t.Fatalf("decisions without cursor = %v, want %v", decisionTokens(wantLog), want)
	}
	if len(config) != len(snapshot) {
		t.Fatal("Handle mutated the caller's config map")
	}
	if _, ok := config[scopecursor.HostConfigKey]; !ok {
		t.Fatal("Handle removed host_scope_cursor from the caller's config map")
	}
}

// TestHandleFailsOpenOnMalformedHostScopeCursor proves every unusable cursor
// shape is a safe miss: success, byte-identical output, one bounded
// ignored_invalid line followed by the miss decision.
func TestHandleFailsOpenOnMalformedHostScopeCursor(t *testing.T) {
	t.Parallel()

	want, _ := cursorOutput(t, handlerTargetConfig())
	oversized := validHostScopeCursor()
	oversized["cursor_value"] = strings.Repeat("x", scopecursor.MaxCursorValueBytes+1)
	badTime := validHostScopeCursor()
	badTime["watermark_at"] = "yesterday"
	badMeta := validHostScopeCursor()
	badMeta["metadata"] = map[string]any{strings.Repeat("k", scopecursor.MaxMetadataKeyBytes+1): "v"}
	unknownField := validHostScopeCursor()
	unknownField["surprise"] = true

	tests := []struct {
		name       string
		value      any
		wantReason string
	}{
		{"string", "not-an-object", scopecursor.InvalidReasonNotObject},
		{"number", 7, scopecursor.InvalidReasonNotObject},
		{"array", []any{"a"}, scopecursor.InvalidReasonNotObject},
		{"unknown field", unknownField, scopecursor.InvalidReasonDecodeFailed},
		{"wrong field type", map[string]any{"cas_version": "x"}, scopecursor.InvalidReasonDecodeFailed},
		{"oversized value", oversized, scopecursor.InvalidReasonBoundsExceeded},
		{"bad timestamp", badTime, scopecursor.InvalidReasonInvalidTime},
		{"bad metadata", badMeta, scopecursor.InvalidReasonInvalidMetadata},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, log := cursorOutput(t, withHostScopeCursor(tt.value))
			if !bytes.Equal(got, want) {
				t.Fatalf("output differs from the no-cursor run\n got: %s\nwant: %s", got, want)
			}
			if strings.Contains(string(got), `"cursor"`) {
				t.Fatalf("the SDK result must not embed a cursor field: %s", got)
			}
			if lines := strings.Count(log, `"event":"scope_cursor"`); lines != 2 {
				t.Fatalf("scope_cursor log lines = %d, want ignored_invalid then miss: %q", lines, log)
			}
			if !strings.Contains(log, `"cursor_decision":"miss"`) {
				t.Fatalf("log %q missing the miss decision", log)
			}
			for _, fragment := range []string{`"event":"scope_cursor"`, `"cursor_decision":"ignored_invalid"`, `"reason":"` + tt.wantReason + `"`} {
				if !strings.Contains(log, fragment) {
					t.Fatalf("log %q missing %s", log, fragment)
				}
			}
			if strings.Contains(log, "xxxx") || strings.Contains(log, "not-an-object") {
				t.Fatalf("log echoed raw cursor content: %q", log)
			}
		})
	}
}

// TestHandleToleratesNullHostScopeCursorWithoutLogging proves a nil value is
// treated as absent and stays silent.
func TestHandleToleratesNullHostScopeCursorWithoutLogging(t *testing.T) {
	t.Parallel()

	want, wantLog := cursorOutput(t, handlerTargetConfig())
	got, log := cursorOutput(t, withHostScopeCursor(nil))
	if !bytes.Equal(got, want) {
		t.Fatalf("output differs from the no-cursor run\n got: %s\nwant: %s", got, want)
	}
	// The scope_cursor line carries a wall-clock timestamp, so runs are
	// compared with it normalized away; everything else must match exactly.
	if normalizeLogTime(log) != normalizeLogTime(wantLog) {
		t.Fatalf("log = %q, want the no-cursor log %q", log, wantLog)
	}
}

// normalizeLogTime strips the slog wall-clock timestamp from captured log
// lines so two runs are comparable field for field.
func normalizeLogTime(log string) string {
	return regexp.MustCompile(`"time":"[^"]*",?`).ReplaceAllString(log, "")
}

// TestHandleToleratesHostScopeCursorWithTargetsEnvelope covers the
// {"targets":[...]} activation shape carrying the cursor at the top level.
func TestHandleToleratesHostScopeCursorWithTargetsEnvelope(t *testing.T) {
	t.Parallel()

	envelope := func(withCursor bool) map[string]any {
		config := map[string]any{"targets": []any{handlerTargetConfig()}}
		if withCursor {
			config[scopecursor.HostConfigKey] = validHostScopeCursor()
		}
		return config
	}
	want, _ := cursorOutput(t, envelope(false))
	got, _ := cursorOutput(t, envelope(true))
	if !bytes.Equal(got, want) {
		t.Fatalf("envelope output differs\n got: %s\nwant: %s", got, want)
	}
}

// TestResolveTargetStripsHostScopeCursor proves direct resolveTarget callers
// are tolerant too, while genuinely unknown keys still fail closed.
func TestResolveTargetStripsHostScopeCursor(t *testing.T) {
	t.Parallel()

	scope := "oci-registry://registry-1.docker.io/library/busybox"
	noEnv := func(string) string { return "" }
	for _, value := range []any{validHostScopeCursor(), "garbage", nil} {
		if _, _, err := resolveTarget(withHostScopeCursor(value), scope, noEnv); err != nil {
			t.Fatalf("resolveTarget(cursor=%v) error = %v, want tolerance", value, err)
		}
	}
	config := handlerTargetConfig()
	config["surprise_key"] = 1
	if _, _, err := resolveTarget(config, scope, noEnv); err == nil {
		t.Fatal("unknown key must still fail closed")
	}
}
