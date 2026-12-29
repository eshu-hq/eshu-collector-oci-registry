// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
	"github.com/eshu-hq/eshu-sdk/collector/scopecursor"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// degradedWarningCodes are the in-band warning codes that mark a scan as
// degraded coverage: the registry hid the referrers API, the tag list
// exceeded the bounded window, account-wide repository discovery was
// truncated, or a tag or index child manifest could not be read. Other
// warnings (computed digests, config-blob reads) are informational and keep
// the generation complete.
var degradedWarningCodes = map[string]struct{}{
	oci.WarningUnsupportedReferrersAPI: {},
	oci.WarningTagListTruncated:        {},
	oci.WarningRepositoryListTruncated: {},
	oci.WarningMissingManifestDigest:   {},
}

const (
	maxDeadlineMargin     = 2 * time.Second
	deadlineMarginDivisor = 20
)

// errClaimDeadline is the cancellation cause of a context that ended because
// the claim lease deadline (less its margin) was reached. It tells that stop
// apart from a host cancel and from the configured claim timeout.
var errClaimDeadline = errors.New("claim lease deadline reached")

// Handler runs one claim. The zero value is usable: it reads the process
// environment, the wall clock, and the real per-provider registry HTTP
// clients.
type Handler struct {
	// Getenv resolves credential environment variables; nil selects os.Getenv,
	// so the zero value reads the process environment.
	Getenv func(string) string
	// Now supplies the clock; nil selects time.Now.
	Now func() time.Time
	// NewClient builds registry clients; nil selects the provider factory.
	NewClient runtime.ClientFactory
	// Discoverer enumerates repositories for multi-repository targets; nil
	// falls back to NewClient if it implements RepositoryDiscoverer.
	Discoverer runtime.RepositoryDiscoverer
	// Logger receives canonical trace-correlated structured JSON logs for the
	// claim and the underlying oci/runtime scan. When non-nil, claim outcomes
	// and scope-cursor decisions are written through Logger instead of Log.
	Logger *slog.Logger
	// Log receives bounded JSON diagnostic lines per claim when Logger is nil.
	// Nil discards them.
	Log io.Writer
	// Meter records live bounded OTEL metrics for the claim. Nil uses a no-op
	// meter.
	Meter metric.Meter
	// Tracer emits bracketed oci_registry.* spans for the claim. Nil uses a
	// no-op tracer.
	Tracer trace.Tracer
	// CollectTelemetry snapshots recorded in-process OTEL metrics for
	// Result.Telemetry relay. Called with context.WithoutCancel(ctx) and
	// subject to the post-telemetry MaxResultBytes cap.
	CollectTelemetry func(context.Context) (*sdk.Telemetry, error)
	// Limits bounds one claim's emission; the zero value selects defaults.
	Limits ResourceUse
}

func (h Handler) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

func (h Handler) getenv(key string) string {
	if h.Getenv != nil {
		return h.Getenv(key)
	}
	return os.Getenv(key)
}

func (h Handler) limits() ResourceUse {
	return h.Limits.withDefaults()
}

// Handle collects the repository named by the claim and returns the SDK
// result the host validates and commits. It never returns facts together with
// a failure state, never lets a credential into a result, and echoes the
// claim unchanged so the host's identity check passes. A host cancellation
// returns an error instead of a result so nothing commits for a dead claim.
func (h Handler) Handle(ctx context.Context, request Request) (sdk.Result, error) {
	result, _, err := h.HandleWithCursor(ctx, request)
	return result, err
}

// HandleWithCursor is Handle plus the host scope cursor decision (Class B
// index digest). The returned update is nil on retryable and terminal results
// ("send no cursor field"). On a committed partial or degraded complete result
// it emits an unconfirmed sentinel advance
// (cursor_value="oci-registry-unconfirmed", hold=false, no metadata) so any
// prior clean digest is overwritten instead of held. On a clean complete claim
// whose freshness hint equals a fresh, guard-matching host cursor, it returns
// an unchanged result with no facts and preserves the cursor; otherwise it
// emits in full and advances the cursor to the hint. A bad injected cursor is
// a safe miss, never an error.
func (h Handler) HandleWithCursor(ctx context.Context, request Request) (sdk.Result, *scopecursor.Update, error) {
	wallStart := time.Now()
	started := h.now()
	claim := request.Claim
	rec := newTelemetryRecorder(h.Meter)

	claimCtx, claimSpan := h.tracer().Start(ctx, SpanClaim)
	defer claimSpan.End()

	finishFailure := func(provider oci.Provider, failure Failure, latency time.Duration, limits ResourceUse) sdk.Result {
		res := failureResult(claim, started, failure, latency)
		fc := closedFailureClass(failure.Class)
		claimSpan.SetAttributes(
			attribute.String("oci_registry.provider", closedProvider(provider)),
			attribute.String("oci_registry.outcome", closedOutcome(string(res.State))),
			attribute.String("oci_registry.failure_class", fc),
		)
		claimSpan.SetStatus(codes.Error, fc)
		rec.recordClaim(claimCtx, provider, string(res.State), failure.Class, time.Since(wallStart), nil, encodedWireSize(res, nil))
		h.attachTelemetry(claimCtx, &res, nil, limits)
		h.logFailure(claimCtx, claim, failure)
		return res
	}
	finishConfigFailure := func(provider oci.Provider, err error, limits ResourceUse) sdk.Result {
		res := budgetResult(claim, started, FailureInvalidConfig)
		claimSpan.SetAttributes(
			attribute.String("oci_registry.provider", closedProvider(provider)),
			attribute.String("oci_registry.outcome", string(res.State)),
			attribute.String("oci_registry.failure_class", FailureInvalidConfig),
		)
		claimSpan.SetStatus(codes.Error, FailureInvalidConfig)
		rec.recordClaim(claimCtx, provider, string(res.State), FailureInvalidConfig, time.Since(wallStart), nil, encodedWireSize(res, nil))
		h.attachTelemetry(claimCtx, &res, nil, limits)
		h.logConfigFailure(claimCtx, claim, err)
		return res
	}

	cursor, config := extractHostCursor(request.Config)
	if cursor.invalidReason != "" {
		// A bad host cursor is a safe miss, never terminal.
		h.logCursorDecision(claimCtx, scopecursor.DecisionIgnoredInvalid, cursor.invalidReason)
		rec.recordCursorDecision(claimCtx, scopecursor.DecisionIgnoredInvalid, cursor.invalidReason)
	}
	target, configLimits, err := resolveTarget(config, claim.Scope.ID, h.getenv)
	if err != nil {
		limits := h.limits()
		var regErr regfail.RegistryFailure
		if errors.As(err, &regErr) {
			return finishFailure("", classifyFailure(claimCtx, err), 0, limits), nil, nil
		}
		return finishConfigFailure("", err, limits), nil, nil
	}
	// The activation's limits win where set; the handler value fills the
	// gaps, then the built-in defaults.
	limits := configLimits.overlay(h.limits())
	token, err := fencingToken(claim.FencingToken)
	if err != nil {
		return finishConfigFailure(target.Provider, err, limits), nil, nil
	}
	runCtx, cancel, ok := claimContext(claimCtx, claim, started, limits)
	defer cancel()
	if !ok {
		return finishFailure(target.Provider, Failure{Class: FailureClaimDeadline}, 0, limits), nil, nil
	}
	factory := h.NewClient
	if factory == nil {
		factory = providerFactory{}
	}
	source := runtime.Source{
		Config: runtime.Config{
			CollectorInstanceID: claim.InstanceID,
			Targets:             []runtime.TargetConfig{target},
		},
		ClientFactory:        factory,
		RepositoryDiscoverer: h.Discoverer,
		Logger:               h.Logger,
		Clock:                h.Now,
	}

	scanCtx, scanSpan := h.tracer().Start(
		runCtx,
		SpanScan,
		trace.WithAttributes(
			attribute.String("oci_registry.provider", closedProvider(target.Provider)),
			attribute.String("oci_registry.scan_mode", closedScanMode(target.IsDiscoveryTarget())),
			attribute.String("oci_registry.tls_mode", closedTLSMode(target.TLSMode())),
		),
	)
	scanWallStart := time.Now()
	collected, matched, err := source.ScanClaim(scanCtx, claim.Scope.ID, claim.GenerationID, token)
	rec.recordScan(claimCtx, target.Provider, target.IsDiscoveryTarget(), time.Since(scanWallStart))
	if err != nil || stoppedAtClaimDeadline(runCtx) {
		if runCtx.Err() != nil && !stoppedAtClaimDeadline(runCtx) && ctx.Err() != nil {
			scanSpan.SetStatus(codes.Error, regfail.RegistryFailureCanceled)
			scanSpan.End()
			claimSpan.SetAttributes(
				attribute.String("oci_registry.provider", closedProvider(target.Provider)),
				attribute.String("oci_registry.outcome", "canceled"),
				attribute.String("oci_registry.failure_class", regfail.RegistryFailureCanceled),
			)
			claimSpan.SetStatus(codes.Error, regfail.RegistryFailureCanceled)
			rec.recordClaim(claimCtx, target.Provider, "canceled", regfail.RegistryFailureCanceled, time.Since(wallStart), nil, 0)
			h.logCanceled(claimCtx, claim)
			return sdk.Result{}, nil, ctx.Err()
		}
		failure := Failure{}
		if err != nil {
			failure = classifyFailure(runCtx, err)
		}
		if stoppedAtClaimDeadline(runCtx) && (!failure.Terminal || failure.Class == regfail.RegistryFailureCanceled) {
			failure = Failure{Class: FailureClaimDeadline}
		}
		scanSpan.SetStatus(codes.Error, closedFailureClass(failure.Class))
		scanSpan.End()
		return finishFailure(target.Provider, failure, h.now().Sub(started), limits), nil, nil
	}
	scanSpan.SetAttributes(attribute.Int("oci_registry.fact_count", len(collected.Facts)))
	scanSpan.SetStatus(codes.Ok, "")
	scanSpan.End()

	if !matched {
		return finishConfigFailure(target.Provider, errors.New("no configured target matches scope_id"), limits), nil, nil
	}
	fingerprint := cursorConfigFingerprint(claim.InstanceID, target, limits)
	result, update := h.completeClaimResult(claimCtx, target.Provider, claim, collected, started, wallStart, limits, cursor, fingerprint, rec, claimSpan)
	return result, update, nil
}

func (h Handler) completeResult(
	claim sdk.Claim,
	collected runtime.ScanResult,
	started time.Time,
	limits ResourceUse,
	cursor hostCursor,
	fingerprint string,
) (sdk.Result, *scopecursor.Update) {
	return h.completeClaimResult(context.Background(), "", claim, collected, started, time.Now(), limits, cursor, fingerprint, telemetryRecorder{}, nil)
}

func (h Handler) completeClaimResult(
	ctx context.Context,
	provider oci.Provider,
	claim sdk.Claim,
	collected runtime.ScanResult,
	started time.Time,
	wallStart time.Time,
	limits ResourceUse,
	cursor hostCursor,
	fingerprint string,
	rec telemetryRecorder,
	claimSpan trace.Span,
) (sdk.Result, *scopecursor.Update) {
	observedAt := collected.Generation.ObservedAt.UTC()
	if observedAt.IsZero() {
		observedAt = started
	}
	facts := collected.Facts
	if class := checkBudgets(facts, limits); class != "" {
		return h.finishBudgetFailure(ctx, provider, claim, started, wallStart, limits, class, rec, claimSpan), nil
	}
	partial, warnings := degradedCoverage(facts)
	result := sdk.Result{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		State:           sdk.ResultComplete,
		Claim:           claim,
		Generation: sdk.Generation{
			ID:              claim.GenerationID,
			ObservedAt:      observedAt,
			FreshnessHint:   collected.Generation.FreshnessHint,
			TrustedDeletion: collected.Generation.TrustedDeletion,
		},
		Facts: facts,
		Statuses: []sdk.Status{{
			Class:           sdk.StatusComplete,
			FactCount:       len(facts),
			SourceLatencyMS: latencyMillis(h.now().Sub(started)),
		}},
	}
	if partial {
		// Referrer-API and tag-window gaps are committed as warning facts,
		// so the generation stays useful; the partial state tells the
		// operator that some coverage is degraded.
		result.State = sdk.ResultPartial
		result.Statuses = append(result.Statuses, sdk.Status{
			Class: sdk.StatusWarning, Partial: true, WarningCount: warnings,
		})
	}
	if encoded, err := json.Marshal(result); err != nil || len(encoded) > limits.MaxResultBytes {
		return h.finishBudgetFailure(ctx, provider, claim, started, wallStart, limits, FailureResultBudget, rec, claimSpan), nil
	}
	result, update, decision, reason := decideHostCursor(result, cursor, fingerprint, h.now())
	if decision != "" {
		h.logCursorDecision(ctx, decision, reason)
		rec.recordCursorDecision(ctx, decision, reason)
	}
	rec.recordClaim(ctx, provider, string(result.State), "", time.Since(wallStart), result.Facts, encodedWireSize(result, update))
	if claimSpan != nil {
		attrs := []attribute.KeyValue{
			attribute.String("oci_registry.provider", closedProvider(provider)),
			attribute.String("oci_registry.outcome", closedOutcome(string(result.State))),
			attribute.Int("oci_registry.fact_count", len(result.Facts)),
		}
		if decision != "" {
			attrs = append(attrs, attribute.String("oci_registry.cursor_decision", closedCursorDecision(decision)))
		}
		claimSpan.SetAttributes(attrs...)
		claimSpan.SetStatus(codes.Ok, "")
	}
	h.attachTelemetry(ctx, &result, update, limits)
	h.logSuccess(ctx, claim, result)
	return result, update
}

func (h Handler) finishBudgetFailure(
	ctx context.Context,
	provider oci.Provider,
	claim sdk.Claim,
	started time.Time,
	wallStart time.Time,
	limits ResourceUse,
	class string,
	rec telemetryRecorder,
	claimSpan trace.Span,
) sdk.Result {
	res := budgetResult(claim, started, class)
	fc := closedFailureClass(class)
	if claimSpan != nil {
		claimSpan.SetAttributes(
			attribute.String("oci_registry.provider", closedProvider(provider)),
			attribute.String("oci_registry.outcome", string(res.State)),
			attribute.String("oci_registry.failure_class", fc),
		)
		claimSpan.SetStatus(codes.Error, fc)
	}
	rec.recordClaim(ctx, provider, string(res.State), class, time.Since(wallStart), nil, encodedWireSize(res, nil))
	h.attachTelemetry(ctx, &res, nil, limits)
	h.logFailure(ctx, claim, Failure{Class: class})
	return res
}

// degradedCoverage reports whether the scan carries degraded coverage: any
// warning fact whose code is in degradedWarningCodes.
func degradedCoverage(facts []sdk.Fact) (bool, int) {
	warnings := 0
	degraded := false
	for _, fact := range facts {
		if fact.Kind != oci.FactKindWarning {
			continue
		}
		warnings++
		if code, ok := fact.Payload["warning_code"].(string); ok {
			if _, isDegraded := degradedWarningCodes[code]; isDegraded {
				degraded = true
			}
		}
	}
	return degraded, warnings
}

// checkBudgets returns the failure class of the first exhausted bound, or "".
func checkBudgets(facts []sdk.Fact, limits ResourceUse) string {
	if len(facts) > limits.MaxRecordsPerClaim {
		return FailureRecordBudget
	}
	for _, fact := range facts {
		encoded, err := json.Marshal(fact.Payload)
		if err != nil || len(encoded) > limits.MaxPayloadBytes {
			return FailurePayloadBudget
		}
	}
	return ""
}

// clampedDeadlineTimeout returns how long the collector may work on a claim:
// the time left until deadline minus a safety margin of min(2s, 5% of the time
// left). The host kills the process at the deadline, so the collector stops
// starting provider calls a little earlier and ends with a retryable result
// of its own instead of being killed mid-request.
func clampedDeadlineTimeout(now, deadline time.Time, budget time.Duration) (time.Duration, bool) {
	if deadline.IsZero() {
		return budget, true
	}
	remaining := deadline.Sub(now)
	if remaining <= 0 {
		return 0, false
	}
	margin := min(maxDeadlineMargin, remaining/deadlineMarginDivisor)
	if timeout := remaining - margin; timeout < budget {
		return timeout, true
	}
	return budget, true
}

// claimContext bounds the collection by the claim lease deadline (less its
// margin) and the configured claim timeout, whichever is shorter. A context
// that ends at the lease bound carries errClaimDeadline as its cause. ok is
// false when the lease is already spent.
func claimContext(
	ctx context.Context,
	claim sdk.Claim,
	now time.Time,
	limits ResourceUse,
) (context.Context, context.CancelFunc, bool) {
	budget := time.Duration(limits.ClaimTimeoutSeconds) * time.Second
	var cause error
	timeout := budget
	if !claim.Deadline.IsZero() {
		deadline := claim.Deadline.UTC()
		if !deadline.After(now) {
			return ctx, func() {}, false
		}
		var bounded bool
		timeout, bounded = clampedDeadlineTimeout(now, deadline, budget)
		if !bounded {
			return ctx, func() {}, false
		}
		if timeout < budget {
			cause = errClaimDeadline
		}
	}
	runCtx, cancel := context.WithTimeoutCause(ctx, timeout, cause)
	return runCtx, cancel, true
}

// stoppedAtClaimDeadline reports whether ctx ended because the claim lease
// deadline was reached, as opposed to a host cancel or the claim timeout.
func stoppedAtClaimDeadline(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errClaimDeadline)
}
