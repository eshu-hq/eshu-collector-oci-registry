// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
	"github.com/eshu-hq/eshu-sdk/collector/scopecursor"
	"github.com/eshu-hq/eshu-sdk/collector/transport"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// Live OTEL metric names emitted under manifest.yaml's telemetry.metricsPrefix
// and relayed in collector.Result.Telemetry.
const (
	MetricClaimsTotal          = MetricsPrefix + "claims_total"
	MetricClaimDurationSeconds = MetricsPrefix + "claim_duration_seconds"
	MetricScanDurationSeconds  = MetricsPrefix + "scan_duration_seconds"
	MetricFactsTotal           = MetricsPrefix + "facts_total"
	MetricCursorDecisionsTotal = MetricsPrefix + "cursor_decisions_total"
	MetricResultBytes          = MetricsPrefix + "result_bytes"
)

// Span names emitted for each claim execution.
const (
	SpanClaim = "oci_registry.claim"
	SpanScan  = "oci_registry.scan"
)

// Explicit histogram bucket boundaries for seconds and bytes histograms.
// Never rely on OTEL SDK default millisecond buckets.
var (
	secondsHistogramBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}
	bytesHistogramBuckets   = []float64{256, 1024, 4096, 16384, 65536, 262144, 1048576, 4194304}
)

type telemetryRecorder struct {
	claimsTotal          metric.Int64Counter
	claimDurationSeconds metric.Float64Histogram
	scanDurationSeconds  metric.Float64Histogram
	factsTotal           metric.Int64Counter
	cursorDecisionsTotal metric.Int64Counter
	resultBytes          metric.Int64Histogram
}

func newTelemetryRecorder(meter metric.Meter) telemetryRecorder {
	if meter == nil {
		meter = metricnoop.NewMeterProvider().Meter("")
	}
	claimsTotal, _ := meter.Int64Counter(
		MetricClaimsTotal,
		metric.WithUnit("{claim}"),
		metric.WithDescription("Total OCI registry collector claims handled by provider, outcome, and failure class."),
	)
	claimDurationSeconds, _ := meter.Float64Histogram(
		MetricClaimDurationSeconds,
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(secondsHistogramBuckets...),
		metric.WithDescription("End-to-end duration of one OCI registry collector claim in seconds."),
	)
	scanDurationSeconds, _ := meter.Float64Histogram(
		MetricScanDurationSeconds,
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(secondsHistogramBuckets...),
		metric.WithDescription("Duration of the OCI registry scan phase in seconds."),
	)
	factsTotal, _ := meter.Int64Counter(
		MetricFactsTotal,
		metric.WithUnit("{fact}"),
		metric.WithDescription("Total OCI registry facts emitted by provider and fact kind."),
	)
	cursorDecisionsTotal, _ := meter.Int64Counter(
		MetricCursorDecisionsTotal,
		metric.WithUnit("{decision}"),
		metric.WithDescription("Total host scope-cursor decisions by closed decision and reason."),
	)
	resultBytes, _ := meter.Int64Histogram(
		MetricResultBytes,
		metric.WithUnit("By"),
		metric.WithExplicitBucketBoundaries(bytesHistogramBuckets...),
		metric.WithDescription("Encoded collector wire result size in bytes before telemetry attachment."),
	)
	return telemetryRecorder{
		claimsTotal:          claimsTotal,
		claimDurationSeconds: claimDurationSeconds,
		scanDurationSeconds:  scanDurationSeconds,
		factsTotal:           factsTotal,
		cursorDecisionsTotal: cursorDecisionsTotal,
		resultBytes:          resultBytes,
	}
}

func (r telemetryRecorder) recordCursorDecision(ctx context.Context, decision scopecursor.Decision, reason string) {
	if r.cursorDecisionsTotal == nil {
		return
	}
	r.cursorDecisionsTotal.Add(
		context.WithoutCancel(ctx),
		1,
		metric.WithAttributes(
			attribute.String("decision", closedCursorDecision(decision)),
			attribute.String("reason", closedCursorReason(reason)),
		),
	)
}

func (r telemetryRecorder) recordScan(ctx context.Context, provider oci.Provider, discovery bool, duration time.Duration) {
	if r.scanDurationSeconds == nil {
		return
	}
	secs := duration.Seconds()
	if secs < 0 {
		secs = 0
	}
	r.scanDurationSeconds.Record(
		context.WithoutCancel(ctx),
		secs,
		metric.WithAttributes(
			attribute.String("provider", closedProvider(provider)),
			attribute.String("mode", closedScanMode(discovery)),
		),
	)
}

func (r telemetryRecorder) recordClaim(
	ctx context.Context,
	provider oci.Provider,
	outcome string,
	failureClass string,
	duration time.Duration,
	facts []sdk.Fact,
	encodedBytes int64,
) {
	safeCtx := context.WithoutCancel(ctx)
	prov := closedProvider(provider)
	out := closedOutcome(outcome)
	fc := closedFailureClass(failureClass)
	if r.claimsTotal != nil {
		r.claimsTotal.Add(
			safeCtx,
			1,
			metric.WithAttributes(
				attribute.String("provider", prov),
				attribute.String("outcome", out),
				attribute.String("failure_class", fc),
			),
		)
	}
	if r.claimDurationSeconds != nil {
		secs := duration.Seconds()
		if secs < 0 {
			secs = 0
		}
		r.claimDurationSeconds.Record(
			safeCtx,
			secs,
			metric.WithAttributes(
				attribute.String("provider", prov),
				attribute.String("outcome", out),
			),
		)
	}
	if r.factsTotal != nil && len(facts) > 0 {
		counts := make(map[string]int64, len(FactKinds()))
		for _, fact := range facts {
			counts[closedFactKind(fact.Kind)]++
		}
		for kind, count := range counts {
			r.factsTotal.Add(
				safeCtx,
				count,
				metric.WithAttributes(
					attribute.String("provider", prov),
					attribute.String("fact_kind", kind),
				),
			)
		}
	}
	if r.resultBytes != nil && encodedBytes > 0 {
		r.resultBytes.Record(
			safeCtx,
			encodedBytes,
			metric.WithAttributes(
				attribute.String("outcome", out),
			),
		)
	}
}

func (h Handler) tracer() trace.Tracer {
	if h.Tracer != nil {
		return h.Tracer
	}
	return tracenoop.NewTracerProvider().Tracer("")
}

// attachTelemetry snapshots in-process OTEL metrics using a cancel-safe
// context, attaches them to result.Telemetry, and enforces limits.MaxResultBytes
// against the post-telemetry wire encoding. If attaching telemetry pushes the
// encoded JSON over MaxResultBytes, telemetry is dropped with a bounded
// canonical WARN so collected facts and cursor updates survive.
func (h Handler) attachTelemetry(ctx context.Context, result *sdk.Result, update *scopecursor.Update, limits ResourceUse) {
	if h.CollectTelemetry == nil || result == nil {
		return
	}
	safeCtx := context.WithoutCancel(ctx)
	tel, err := h.CollectTelemetry(safeCtx)
	if err != nil {
		h.logTelemetryWarn(safeCtx, "collect_failed", 0, limits.MaxResultBytes)
		return
	}
	if tel == nil {
		return
	}
	result.Telemetry = tel
	encoded, err := scopecursor.MarshalResult(*result, update)
	if err != nil {
		result.Telemetry = nil
		h.logTelemetryWarn(safeCtx, "marshal_failed", 0, limits.MaxResultBytes)
		return
	}
	if len(encoded) > limits.MaxResultBytes {
		result.Telemetry = nil
		h.logTelemetryWarn(safeCtx, "result_budget_exceeded", len(encoded), limits.MaxResultBytes)
	}
}

func encodedWireSize(result sdk.Result, update *scopecursor.Update) int64 {
	raw, err := scopecursor.MarshalResult(result, update)
	if err != nil {
		return 0
	}
	return int64(len(raw))
}

// Strict closed-set allowlists for all metric labels, span attributes, and
// bounded diagnostic reason codes. No registry host, repository, tag, digest,
// URI, or credential may ever pass through these helpers.

func closedProvider(provider oci.Provider) string {
	switch provider {
	case oci.ProviderDockerHub:
		return string(oci.ProviderDockerHub)
	case oci.ProviderECR:
		return string(oci.ProviderECR)
	case oci.ProviderGHCR:
		return string(oci.ProviderGHCR)
	case oci.ProviderHarbor:
		return string(oci.ProviderHarbor)
	case oci.ProviderJFrog:
		return string(oci.ProviderJFrog)
	case oci.ProviderGoogleArtifactRegistry:
		return string(oci.ProviderGoogleArtifactRegistry)
	case oci.ProviderAzureContainerRegistry:
		return string(oci.ProviderAzureContainerRegistry)
	default:
		return "unknown"
	}
}

func closedOutcome(outcome string) string {
	switch outcome {
	case string(sdk.ResultComplete):
		return string(sdk.ResultComplete)
	case string(sdk.ResultPartial):
		return string(sdk.ResultPartial)
	case string(sdk.ResultUnchanged):
		return string(sdk.ResultUnchanged)
	case string(sdk.ResultRetryable):
		return string(sdk.ResultRetryable)
	case string(sdk.ResultTerminal):
		return string(sdk.ResultTerminal)
	case "canceled":
		return "canceled"
	default:
		return "error"
	}
}

func closedFailureClass(class string) string {
	switch class {
	case "":
		return "none"
	case FailureInvalidConfig,
		FailureClaimDeadline,
		FailureRecordBudget,
		FailurePayloadBudget,
		FailureResultBudget,
		regfail.RegistryFailureAuthDenied,
		regfail.RegistryFailureNotFound,
		regfail.RegistryFailureRateLimited,
		regfail.RegistryFailureRetryable,
		regfail.RegistryFailureTerminal,
		regfail.RegistryFailureCanceled:
		return class
	default:
		return "other"
	}
}

func closedFactKind(kind string) string {
	switch kind {
	case FactKindRepository,
		FactKindTagObservation,
		FactKindManifest,
		FactKindIndex,
		FactKindDescriptor,
		FactKindReferrer,
		FactKindWarning:
		return kind
	default:
		return "other"
	}
}

func closedCursorDecision(decision scopecursor.Decision) string {
	switch decision {
	case scopecursor.DecisionMiss,
		scopecursor.DecisionUnchanged,
		scopecursor.DecisionAdvanced,
		scopecursor.DecisionHeld,
		scopecursor.DecisionIgnoredInvalid,
		scopecursor.DecisionBackstopForced:
		return string(decision)
	default:
		return "other"
	}
}

func closedCursorReason(reason string) string {
	switch reason {
	case "":
		return "none"
	case scopecursor.InvalidReasonNotObject,
		scopecursor.InvalidReasonDecodeFailed,
		scopecursor.InvalidReasonBoundsExceeded,
		scopecursor.InvalidReasonInvalidTime,
		scopecursor.InvalidReasonInvalidMetadata,
		"guard_mismatch",
		"unconfirmed":
		return reason
	default:
		return "other"
	}
}

func closedCursorLogReason(reason string) string {
	if reason == "" {
		return ""
	}
	return closedCursorReason(reason)
}

func closedScanMode(discovery bool) string {
	if discovery {
		return "discovery"
	}
	return "single_repo"
}

func closedTLSMode(mode transport.TLSMode) string {
	switch mode {
	case transport.TLSModeSystem:
		return string(transport.TLSModeSystem)
	case transport.TLSModeCustomCA:
		return string(transport.TLSModeCustomCA)
	case transport.TLSModeInsecureSkipVerify:
		return string(transport.TLSModeInsecureSkipVerify)
	default:
		return "unknown"
	}
}
