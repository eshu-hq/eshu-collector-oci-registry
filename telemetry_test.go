// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
	"github.com/eshu-hq/eshu-sdk/collector/scopecursor"
	sdkotel "github.com/eshu-hq/eshu-sdk/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func bootstrapTestTelemetry(t *testing.T, tc *sdk.TraceContext) (context.Context, *sdkotel.CollectorRuntime, *tracetest.SpanRecorder, *bytes.Buffer) {
	t.Helper()
	var logBuf bytes.Buffer
	ctx, rt, err := sdkotel.BootstrapCollector(context.Background(), sdkotel.CollectorConfig{
		ServiceName:            "eshu-collector-oci-registry",
		ServiceVersion:         "0.4.1",
		Component:              "collector",
		RuntimeRole:            "collector",
		LogWriter:              &logBuf,
		DisableGlobalProviders: true,
	}, sdk.Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           handlerClaim(),
		Contract:        Contract(),
		TraceContext:    tc,
	})
	if err != nil {
		t.Fatalf("BootstrapCollector() error = %v", err)
	}
	sr := tracetest.NewSpanRecorder()
	rt.TracerProvider.RegisterSpanProcessor(sr)
	return ctx, rt, sr, &logBuf
}

func instrumentedHandler(client runtime.RegistryClient, rt *sdkotel.CollectorRuntime) Handler {
	h := handlerWith(client)
	h.Logger = rt.Logger
	h.Meter = rt.Meter("")
	h.Tracer = rt.Tracer("")
	h.CollectTelemetry = rt.CollectTelemetry
	return h
}

func assertValidCanonicalJSONLogs(t *testing.T, raw string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		t.Fatal("expected canonical JSON log lines on stderr, got empty output")
	}
	lines := strings.Split(trimmed, "\n")
	records := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("stderr line is not valid JSON: %q (%v)", line, err)
		}
		for _, key := range []string{"timestamp", "severity_text", "message", "service_name", "component", "runtime_role"} {
			if _, ok := rec[key]; !ok {
				t.Fatalf("canonical log line missing %q: %s", key, line)
			}
		}
		records = append(records, rec)
	}
	return records
}

// TestTelemetryMetricsExplicitBucketsSpansAndRuntimeLogs proves live OTEL
// metrics use explicit seconds/bytes bucket boundaries, closed-set labels with
// zero host/repo/digest/secret leakage, real bracketed oci_registry.* spans
// parented to host W3C trace context, and trace-correlated oci/runtime logs.
func TestTelemetryMetricsExplicitBucketsSpansAndRuntimeLogs(t *testing.T) {
	t.Parallel()

	const (
		hostTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
		hostSpanID  = "00f067aa0ba902b7"
	)
	ctx, rt, sr, logBuf := bootstrapTestTelemetry(t, &sdk.TraceContext{
		Traceparent: "00-" + hostTraceID + "-" + hostSpanID + "-01",
		Tracestate:  "eshu=test",
	})

	h := instrumentedHandler(fullHandlerClient(t), rt)
	result, update, err := h.HandleWithCursor(ctx, Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           handlerClaim(),
		Contract:        Contract(),
		Config:          handlerTargetConfig(),
	})
	if err != nil {
		t.Fatalf("HandleWithCursor() error = %v", err)
	}
	if err := rt.Shutdown(context.WithoutCancel(ctx)); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if result.State != sdk.ResultComplete || update == nil {
		t.Fatalf("result state=%q update=%+v, want complete with cursor update", result.State, update)
	}
	if _, err := sdk.NewValidator(Contract()).ValidateResult(result); err != nil {
		t.Fatalf("ValidateResult() error = %v", err)
	}
	if result.Telemetry == nil {
		t.Fatal("result.Telemetry = nil, want populated live OTEL metrics")
	}

	assertTelemetryMetricsValid(t, result.Telemetry)
	claimSpan, scanSpan := assertHappySpansValid(t, sr.Ended(), hostTraceID, hostSpanID)
	assertTraceCorrelatedLogs(t, logBuf.String(), hostTraceID, claimSpan, scanSpan)
}

func assertTelemetryMetricsValid(t *testing.T, tel *sdk.Telemetry) {
	t.Helper()
	seenCounters := map[string]bool{}
	for _, c := range tel.Counters {
		if !strings.HasPrefix(c.Name, MetricsPrefix) {
			t.Errorf("counter %q does not start with %q", c.Name, MetricsPrefix)
		}
		seenCounters[c.Name] = true
		for k, v := range c.Labels {
			for _, forbidden := range []string{"registry-1.docker.io", "library/busybox", "latest", "sha256:", "https://"} {
				if strings.Contains(v, forbidden) {
					t.Errorf("counter %s label %s=%q leaks forbidden token %q", c.Name, k, v, forbidden)
				}
			}
		}
	}
	for _, want := range []string{MetricClaimsTotal, MetricFactsTotal, MetricCursorDecisionsTotal} {
		if !seenCounters[want] {
			t.Errorf("missing expected counter %q in %+v", want, tel.Counters)
		}
	}

	seenHistograms := map[string]bool{}
	for _, hist := range tel.Histograms {
		if !strings.HasPrefix(hist.Name, MetricsPrefix) {
			t.Errorf("histogram %q does not start with %q", hist.Name, MetricsPrefix)
		}
		seenHistograms[hist.Name] = true
		switch hist.Name {
		case MetricClaimDurationSeconds, MetricScanDurationSeconds:
			if !slices.Equal(hist.Bounds, secondsHistogramBuckets) {
				t.Errorf("%s bounds = %v, want %v", hist.Name, hist.Bounds, secondsHistogramBuckets)
			}
		case MetricResultBytes:
			if !slices.Equal(hist.Bounds, bytesHistogramBuckets) {
				t.Errorf("%s bounds = %v, want %v", hist.Name, hist.Bounds, bytesHistogramBuckets)
			}
		}
		if hist.Count == 0 {
			t.Errorf("histogram %s has count 0", hist.Name)
		}
	}
	for _, want := range []string{MetricClaimDurationSeconds, MetricScanDurationSeconds, MetricResultBytes} {
		if !seenHistograms[want] {
			t.Errorf("missing expected histogram %q in %+v", want, tel.Histograms)
		}
	}
}

func assertHappySpansValid(t *testing.T, ended []sdktraceReadOnlySpan, hostTraceID, hostSpanID string) (trace.SpanContext, trace.SpanContext) {
	t.Helper()
	var claimSpan, scanSpan trace.SpanContext
	var foundClaim, foundScan bool
	for _, sp := range ended {
		if sp.EndTime().Before(sp.StartTime()) {
			t.Errorf("span %s end time precedes start time", sp.Name())
		}
		for _, attr := range sp.Attributes() {
			val := attr.Value.String()
			for _, forbidden := range []string{"registry-1.docker.io", "library/busybox", "latest", "sha256:", "https://"} {
				if strings.Contains(val, forbidden) {
					t.Errorf("span %s attr %s=%q leaks forbidden token %q", sp.Name(), attr.Key, val, forbidden)
				}
			}
		}
		switch sp.Name() {
		case SpanClaim:
			foundClaim = true
			claimSpan = sp.SpanContext()
			if sp.Parent().TraceID().String() != hostTraceID || sp.Parent().SpanID().String() != hostSpanID {
				t.Errorf("claim span parent = %+v, want %s/%s", sp.Parent(), hostTraceID, hostSpanID)
			}
			if sp.Status().Code != codes.Ok {
				t.Errorf("claim span status = %v, want Ok", sp.Status())
			}
		case SpanScan:
			foundScan = true
			scanSpan = sp.SpanContext()
			if sp.Status().Code != codes.Ok {
				t.Errorf("scan span status = %v, want Ok", sp.Status())
			}
		}
	}
	if !foundClaim || !foundScan {
		t.Fatalf("ended spans missing claim (%v) or scan (%v)", foundClaim, foundScan)
	}
	for _, sp := range ended {
		if sp.Name() == SpanScan && sp.Parent().SpanID() != claimSpan.SpanID() {
			t.Errorf("scan span parent = %s, want claim span %s", sp.Parent().SpanID(), claimSpan.SpanID())
		}
	}
	return claimSpan, scanSpan
}

func assertTraceCorrelatedLogs(t *testing.T, raw, hostTraceID string, claimSpan, scanSpan trace.SpanContext) {
	t.Helper()
	records := assertValidCanonicalJSONLogs(t, raw)
	var sawRuntimeScan, sawClaim, sawCursor bool
	for _, rec := range records {
		if rec["trace_id"] != hostTraceID {
			t.Errorf("log record trace_id = %v, want %s: %v", rec["trace_id"], hostTraceID, rec)
		}
		if rec["message"] == "OCI registry scan completed" {
			sawRuntimeScan = true
			if rec["span_id"] != scanSpan.SpanID().String() {
				t.Errorf("runtime scan log span_id = %v, want scan span %s", rec["span_id"], scanSpan.SpanID())
			}
		}
		if rec["event"] == "oci_registry.claim" {
			sawClaim = true
			if rec["span_id"] != claimSpan.SpanID().String() {
				t.Errorf("claim log span_id = %v, want claim span %s", rec["span_id"], claimSpan.SpanID())
			}
		}
		if rec["event"] == "scope_cursor" {
			sawCursor = true
		}
	}
	if !sawRuntimeScan || !sawClaim || !sawCursor {
		t.Fatalf("missing expected canonical logs (runtime=%v claim=%v cursor=%v):\n%s", sawRuntimeScan, sawClaim, sawCursor, raw)
	}
}

// TestPostTelemetryByteCapDropsTelemetryAndPreservesFacts proves the
// post-telemetry byte-cap invariant:
// when attaching Result.Telemetry pushes the encoded wire JSON over
// MaxResultBytes, Result.Telemetry is dropped to nil with a bounded canonical
// WARN log while every collected fact and cursor update survives.
func TestPostTelemetryByteCapDropsTelemetryAndPreservesFacts(t *testing.T) {
	t.Parallel()

	baseResult, baseUpdate, err := handlerWith(fullHandlerClient(t)).HandleWithCursor(context.Background(), Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           handlerClaim(),
		Contract:        Contract(),
		Config:          handlerTargetConfig(),
	})
	if err != nil {
		t.Fatalf("baseline HandleWithCursor() error = %v", err)
	}
	baseWire, err := scopecursor.MarshalResult(baseResult, baseUpdate)
	if err != nil {
		t.Fatalf("MarshalResult(base) error = %v", err)
	}

	tightCap := len(baseWire) + 32

	ctx, rt, _, logBuf := bootstrapTestTelemetry(t, nil)
	defer func() { _ = rt.Shutdown(context.WithoutCancel(ctx)) }()

	h := instrumentedHandler(fullHandlerClient(t), rt)
	h.Limits = ResourceUse{MaxResultBytes: tightCap}
	got, update, err := h.HandleWithCursor(ctx, Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           handlerClaim(),
		Contract:        Contract(),
		Config:          handlerTargetConfig(),
	})
	if err != nil {
		t.Fatalf("HandleWithCursor() error = %v", err)
	}
	if got.State != sdk.ResultComplete || len(got.Facts) != len(baseResult.Facts) {
		t.Fatalf("state=%q facts=%d, want complete with all %d facts preserved", got.State, len(got.Facts), len(baseResult.Facts))
	}
	if got.Telemetry != nil {
		t.Fatalf("result.Telemetry = %+v, want nil when attaching exceeds MaxResultBytes (%d)", got.Telemetry, tightCap)
	}
	wire, err := scopecursor.MarshalResult(got, update)
	if err != nil {
		t.Fatalf("MarshalResult() error = %v", err)
	}
	if len(wire) > tightCap {
		t.Fatalf("wire size = %d, exceeds MaxResultBytes = %d", len(wire), tightCap)
	}

	records := assertValidCanonicalJSONLogs(t, logBuf.String())
	var sawWarn bool
	for _, rec := range records {
		if rec["event"] == "oci_registry.telemetry" && rec["severity_text"] == "WARN" && rec["reason"] == "result_budget_exceeded" {
			sawWarn = true
		}
	}
	if !sawWarn {
		t.Fatalf("expected canonical WARN log for dropped telemetry, got:\n%s", logBuf.String())
	}
}

// TestAttachTelemetryCollectFailureLogsBoundedWarn proves a CollectTelemetry
// error never fails the claim and never echoes raw error text.
func TestAttachTelemetryCollectFailureLogsBoundedWarn(t *testing.T) {
	t.Parallel()

	ctx, rt, _, logBuf := bootstrapTestTelemetry(t, nil)
	defer func() { _ = rt.Shutdown(context.WithoutCancel(ctx)) }()

	const canary = "CANARY_COLLECT_ERR_SECRET_987"
	h := instrumentedHandler(fullHandlerClient(t), rt)
	h.CollectTelemetry = func(context.Context) (*sdk.Telemetry, error) {
		return nil, errors.New("boom: " + canary)
	}
	got, _, err := h.HandleWithCursor(ctx, Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           handlerClaim(),
		Contract:        Contract(),
		Config:          handlerTargetConfig(),
	})
	if err != nil {
		t.Fatalf("HandleWithCursor() error = %v", err)
	}
	if got.State != sdk.ResultComplete || len(got.Facts) == 0 || got.Telemetry != nil {
		t.Fatalf("unexpected result: state=%q facts=%d tel=%+v", got.State, len(got.Facts), got.Telemetry)
	}
	if strings.Contains(logBuf.String(), canary) {
		t.Fatalf("stderr leaked CollectTelemetry error secret: %s", logBuf.String())
	}
	records := assertValidCanonicalJSONLogs(t, logBuf.String())
	var sawWarn bool
	for _, rec := range records {
		if rec["event"] == "oci_registry.telemetry" && rec["severity_text"] == "WARN" && rec["reason"] == "collect_failed" {
			sawWarn = true
		}
	}
	if !sawWarn {
		t.Fatalf("expected bounded collect_failed WARN, got:\n%s", logBuf.String())
	}
}
