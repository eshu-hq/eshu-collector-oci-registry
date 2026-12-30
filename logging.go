// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
	"github.com/eshu-hq/eshu-sdk/collector/scopecursor"
)

// logLine is the bounded diagnostic record written to stderr when Logger is
// nil. Every field is a counter or a fixed-vocabulary token; none carries a
// URL, a provider body, or a secret.
type logLine struct {
	Event        string `json:"event"`
	Outcome      string `json:"outcome"`
	ScopeID      string `json:"scope_id"`
	GenerationID string `json:"generation_id"`
	WorkItemID   string `json:"work_item_id"`
	Attempt      int    `json:"attempt"`
	FailureClass string `json:"failure_class,omitempty"`
	Detail       string `json:"detail,omitempty"`
	Operation    string `json:"operation,omitempty"`
	HTTPStatus   int    `json:"http_status,omitempty"`
	Facts        int    `json:"facts,omitempty"`
}

func (h Handler) logFailure(ctx context.Context, claim sdk.Claim, failure Failure) {
	line := logLine{
		Event: "oci_registry.claim", Outcome: "failure", ScopeID: claim.Scope.ID, GenerationID: claim.GenerationID,
		WorkItemID: claim.WorkItemID, Attempt: claim.Attempt, FailureClass: failure.Class, Detail: failure.Detail,
		Operation: failure.Operation, HTTPStatus: failure.HTTPStatus,
	}
	if h.Logger != nil {
		h.logClaimAttrs(ctx, slog.LevelWarn, "OCI registry claim failed", line)
		return
	}
	h.emit(line)
}

func (h Handler) logConfigFailure(ctx context.Context, claim sdk.Claim, err error) {
	line := logLine{
		Event: "oci_registry.claim", Outcome: "failure", ScopeID: claim.Scope.ID, GenerationID: claim.GenerationID,
		WorkItemID: claim.WorkItemID, Attempt: claim.Attempt, FailureClass: FailureInvalidConfig,
		Detail: closedConfigFailureReason(err),
	}
	if h.Logger != nil {
		h.logClaimAttrs(ctx, slog.LevelWarn, "OCI registry claim configuration invalid", line)
		return
	}
	h.emit(line)
}

func (h Handler) logCanceled(ctx context.Context, claim sdk.Claim) {
	if h.Logger == nil {
		return
	}
	line := logLine{
		Event: "oci_registry.claim", Outcome: "canceled", ScopeID: claim.Scope.ID, GenerationID: claim.GenerationID,
		WorkItemID: claim.WorkItemID, Attempt: claim.Attempt, FailureClass: regfail.RegistryFailureCanceled,
	}
	h.logClaimAttrs(context.WithoutCancel(ctx), slog.LevelWarn, "OCI registry claim canceled", line)
}

func (h Handler) logSuccess(ctx context.Context, claim sdk.Claim, result sdk.Result) {
	line := logLine{
		Event: "oci_registry.claim", Outcome: string(result.State), ScopeID: claim.Scope.ID, GenerationID: claim.GenerationID,
		WorkItemID: claim.WorkItemID, Attempt: claim.Attempt, Facts: len(result.Facts),
	}
	if h.Logger != nil {
		h.logClaimAttrs(ctx, slog.LevelInfo, "OCI registry claim completed", line)
		return
	}
	h.emit(line)
}

func (h Handler) logCursorDecision(ctx context.Context, decision scopecursor.Decision, reason string) {
	if h.Logger != nil {
		attrs := []slog.Attr{
			slog.String("event", "scope_cursor"),
			slog.String("cursor_decision", closedCursorDecision(decision)),
		}
		if closed := closedCursorLogReason(reason); closed != "" {
			attrs = append(attrs, slog.String("reason", closed))
		}
		h.Logger.LogAttrs(ctx, slog.LevelInfo, "OCI registry scope cursor decision", attrs...)
		return
	}
	writeLegacyCursorDecision(ctx, h.Log, decision, reason)
}

func (h Handler) logTelemetryWarn(ctx context.Context, reason string, encodedBytes, maxBytes int) {
	closed := closedTelemetryWarnReason(reason)
	if h.Logger != nil {
		attrs := []slog.Attr{
			slog.String("event", "oci_registry.telemetry"),
			slog.String("reason", closed),
		}
		if encodedBytes > 0 {
			attrs = append(attrs, slog.Int("encoded_bytes", encodedBytes))
		}
		if maxBytes > 0 {
			attrs = append(attrs, slog.Int("max_result_bytes", maxBytes))
		}
		h.Logger.LogAttrs(ctx, slog.LevelWarn, "dropped collector telemetry snapshot", attrs...)
		return
	}
	if h.Log == nil {
		return
	}
	record := struct {
		Event          string `json:"event"`
		SeverityText   string `json:"severity_text"`
		Reason         string `json:"reason"`
		EncodedBytes   int    `json:"encoded_bytes,omitempty"`
		MaxResultBytes int    `json:"max_result_bytes,omitempty"`
	}{
		Event:          "oci_registry.telemetry",
		SeverityText:   "WARN",
		Reason:         closed,
		EncodedBytes:   encodedBytes,
		MaxResultBytes: maxBytes,
	}
	_ = json.NewEncoder(h.Log).Encode(record)
}

func (h Handler) logClaimAttrs(ctx context.Context, level slog.Level, msg string, line logLine) {
	attrs := []slog.Attr{
		slog.String("event", line.Event),
		slog.String("outcome", line.Outcome),
		slog.String("scope_id", line.ScopeID),
		slog.String("generation_id", line.GenerationID),
		slog.String("work_item_id", line.WorkItemID),
		slog.Int("attempt", line.Attempt),
	}
	if line.FailureClass != "" {
		attrs = append(attrs, slog.String("failure_class", line.FailureClass))
	}
	if line.Detail != "" {
		attrs = append(attrs, slog.String("detail", line.Detail))
	}
	if line.Operation != "" {
		attrs = append(attrs, slog.String("operation", line.Operation))
	}
	if line.HTTPStatus != 0 {
		attrs = append(attrs, slog.Int("http_status", line.HTTPStatus))
	}
	if line.Facts != 0 {
		attrs = append(attrs, slog.Int("facts", line.Facts))
	}
	h.Logger.LogAttrs(ctx, level, msg, attrs...)
}

func (h Handler) emit(line logLine) {
	if h.Log == nil {
		return
	}
	encoded, err := json.Marshal(line)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(h.Log, "%s\n", strings.TrimSpace(string(encoded)))
}

func closedTelemetryWarnReason(reason string) string {
	switch reason {
	case "collect_failed", "marshal_failed", "result_budget_exceeded", "shutdown_failed", "invalid_otlp_config", "otel_bootstrap_failed":
		return reason
	default:
		return "other"
	}
}

// closedConfigFailureReason maps configuration validation errors to a closed
// reason token so stderr logs never echo raw config values, URLs, or secrets.
func closedConfigFailureReason(err error) string {
	if err == nil {
		return FailureInvalidConfig
	}
	if errors.Is(err, errLimitsUnknownField) {
		return "unknown_field"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "fencing_token"):
		return "invalid_fencing_token"
	case strings.Contains(msg, "matches scope_id"):
		return "scope_mismatch"
	case strings.Contains(msg, "unknown field"):
		return "unknown_field"
	case strings.Contains(msg, "limits"):
		return "invalid_limits"
	case strings.Contains(msg, "environment variable name"):
		return "invalid_env_ref"
	case strings.Contains(msg, "unsupported provider"):
		return "unsupported_provider"
	case strings.Contains(msg, "source_uri"):
		return "missing_source_uri"
	case strings.Contains(msg, "auth_mode") || strings.Contains(msg, "bearer_token_env") || strings.Contains(msg, "password_env"):
		return "invalid_auth_config"
	default:
		return FailureInvalidConfig
	}
}
