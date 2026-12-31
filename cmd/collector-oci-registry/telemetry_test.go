// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	collector "github.com/eshu-hq/eshu-collector-oci-registry"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
	"github.com/eshu-hq/eshu-sdk/collector/scopecursor"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func assertAllStderrLinesCanonicalJSON(t *testing.T, raw string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		t.Fatal("expected canonical JSON lines on stderr, got empty output")
	}
	lines := strings.Split(trimmed, "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("non-JSON line on stderr: %q (%v)", line, err)
		}
		if rec["service_name"] != serviceName {
			t.Fatalf("stderr JSON missing service_name=%q: %s", serviceName, line)
		}
		out = append(out, rec)
	}
	return out
}

// TestRunClaimExtractsW3CTraceContextFromRequestAndEnvFallback proves W3C
// trace context extraction from request.trace_context (with precedence over
// env) and from TRACEPARENT/TRACESTATE environment fallback, parenting real
// oci_registry.* spans and correlating canonical stderr JSON logs.
func TestRunClaimExtractsW3CTraceContextFromRequestAndEnvFallback(t *testing.T) {
	server := fakeRegistry(t)

	t.Run("request trace_context wins over env", func(t *testing.T) {
		const (
			reqTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
			reqSpanID  = "00f067aa0ba902b7"
			envTraceID = "11111111111111111111111111111111"
			envSpanID  = "2222222222222222"
		)
		var reqObj collector.Request
		if err := json.Unmarshal([]byte(requestFor(t, server.URL)), &reqObj); err != nil {
			t.Fatal(err)
		}
		reqObj.TraceContext = &sdk.TraceContext{
			Traceparent: "00-" + reqTraceID + "-" + reqSpanID + "-01",
			Tracestate:  "eshu=req",
		}
		raw, err := json.Marshal(reqObj)
		if err != nil {
			t.Fatal(err)
		}

		sr := tracetest.NewSpanRecorder()
		var stdout, stderr bytes.Buffer
		env := func(key string) string {
			if key == "TRACEPARENT" {
				return "00-" + envTraceID + "-" + envSpanID + "-01"
			}
			return getenv(key)
		}
		if err := runClaimWithOptions(context.Background(), []string{"--sdk-stdio"}, bytes.NewReader(raw), &stdout, &stderr, env, claimOptions{
			now:                    time.Now,
			disableGlobalProviders: true,
			spanProcessor:          sr,
		}); err != nil {
			t.Fatalf("runClaimWithOptions() error = %v", err)
		}
		var wire scopecursor.WireResult
		if err := json.Unmarshal(stdout.Bytes(), &wire); err != nil {
			t.Fatalf("unmarshal stdout: %v", err)
		}
		if wire.Telemetry == nil || len(wire.Telemetry.Counters) == 0 {
			t.Fatalf("stdout wire Result.Telemetry = %+v, want live metrics", wire.Telemetry)
		}
		records := assertAllStderrLinesCanonicalJSON(t, stderr.String())
		for _, rec := range records {
			if rec["trace_id"] != reqTraceID {
				t.Fatalf("log trace_id = %v, want request trace_id %s", rec["trace_id"], reqTraceID)
			}
		}
		var sawClaimSpan bool
		for _, sp := range sr.Ended() {
			if sp.Name() == collector.SpanClaim && sp.Parent().TraceID().String() == reqTraceID && sp.Parent().SpanID().String() == reqSpanID {
				sawClaimSpan = true
			}
		}
		if !sawClaimSpan {
			t.Fatalf("ended spans missing claim span parented to %s/%s", reqTraceID, reqSpanID)
		}
	})

	t.Run("TRACEPARENT env fallback when request trace_context absent", func(t *testing.T) {
		const (
			envTraceID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			envSpanID  = "bbbbbbbbbbbbbbbb"
		)
		t.Setenv("TRACEPARENT", "00-"+envTraceID+"-"+envSpanID+"-01")
		t.Setenv("TRACESTATE", "eshu=env")

		sr := tracetest.NewSpanRecorder()
		var stdout, stderr bytes.Buffer
		if err := runClaimWithOptions(context.Background(), []string{"--sdk-stdio"}, strings.NewReader(requestFor(t, server.URL)), &stdout, &stderr, getenv, claimOptions{
			now:                    time.Now,
			disableGlobalProviders: true,
			spanProcessor:          sr,
		}); err != nil {
			t.Fatalf("runClaimWithOptions() error = %v", err)
		}
		records := assertAllStderrLinesCanonicalJSON(t, stderr.String())
		for _, rec := range records {
			if rec["trace_id"] != envTraceID {
				t.Fatalf("log trace_id = %v, want env trace_id %s", rec["trace_id"], envTraceID)
			}
		}
		var sawClaimSpan bool
		for _, sp := range sr.Ended() {
			if sp.Name() == collector.SpanClaim && sp.Parent().TraceID().String() == envTraceID && sp.Parent().SpanID().String() == envSpanID {
				sawClaimSpan = true
			}
		}
		if !sawClaimSpan {
			t.Fatalf("ended spans missing claim span parented to env %s/%s", envTraceID, envSpanID)
		}
	})
}

// TestSecretCanaryZeroRawEchoOnStderrAndStdout proves the zero-secret-echo
// invariant: hostile protocol_version, secret tokens in
// OTEL_EXPORTER_OTLP_ENDPOINT (both valid and malformed URLs), hostile flags,
// hostile trace_context, and unreachable OTLP endpoints NEVER echo secrets or
// non-JSON text to stderr or stdout.
func TestSecretCanaryZeroRawEchoOnStderrAndStdout(t *testing.T) {
	server := fakeRegistry(t)

	t.Run("hostile protocol_version never echoed", func(t *testing.T) {
		const canary = "Bearer ghp_CANARY_PROTO_SECRET_99999999"
		var stdout, stderr bytes.Buffer
		err := run(context.Background(), nil, strings.NewReader(`{"protocol_version":"`+canary+`"}`), &stdout, &stderr, getenv)
		if err == nil {
			t.Fatal("expected rejection for hostile protocol_version")
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}
		for _, text := range []string{stderr.String(), stdout.String(), err.Error()} {
			if strings.Contains(text, "CANARY_PROTO_SECRET") || strings.Contains(text, "ghp_") {
				t.Fatalf("leaked hostile protocol_version secret: %q", text)
			}
		}
		records := assertAllStderrLinesCanonicalJSON(t, stderr.String())
		if records[0]["reason"] != "unsupported_protocol" {
			t.Fatalf("reason = %v, want unsupported_protocol", records[0]["reason"])
		}
	})

	t.Run("hostile trace_context and flags never echoed", func(t *testing.T) {
		const canary = "CANARY_TRACE_SECRET_777"
		var stdout, stderr bytes.Buffer
		raw := `{"protocol_version":"` + sdk.ProtocolVersionV1Alpha1 + `","trace_context":{"traceparent":"` + canary + `"},"claim":{},"contract":{}}`
		if err := run(context.Background(), nil, strings.NewReader(raw), &stdout, &stderr, getenv); err == nil {
			t.Fatal("expected rejection for hostile trace_context")
		}
		if strings.Contains(stderr.String(), canary) || stdout.Len() != 0 {
			t.Fatalf("leaked trace_context canary: stderr=%q stdout=%q", stderr.String(), stdout.String())
		}
		assertAllStderrLinesCanonicalJSON(t, stderr.String())

		stdout.Reset()
		stderr.Reset()
		if err := run(context.Background(), []string{"--CANARY_FLAG_SECRET=1"}, strings.NewReader("{}"), &stdout, &stderr, getenv); err == nil {
			t.Fatal("expected rejection for unknown flag")
		}
		if strings.Contains(stderr.String(), "CANARY_FLAG_SECRET") || stdout.Len() != 0 {
			t.Fatalf("leaked unknown flag canary: stderr=%q stdout=%q", stderr.String(), stdout.String())
		}
		assertAllStderrLinesCanonicalJSON(t, stderr.String())
	})

	t.Run("OTEL_EXPORTER_OTLP_ENDPOINT userinfo secrets never echoed", func(t *testing.T) {
		endpoints := []struct {
			name     string
			endpoint string
			canary   string
		}{
			{"malformed URL with userinfo", "http://bot:CANARY_OTLP_MALFORMED_111@bad host:4318", "CANARY_OTLP_MALFORMED_111"},
			{"bare host with userinfo", "bot:CANARY_OTLP_BARE_222@127.0.0.1:1", "CANARY_OTLP_BARE_222"},
			{"valid URL with userinfo", "https://bot:CANARY_OTLP_URL_333@127.0.0.1:1", "CANARY_OTLP_URL_333"},
			{"unsupported scheme with userinfo", "ftp://bot:CANARY_OTLP_FTP_444@127.0.0.1:1", "CANARY_OTLP_FTP_444"},
		}
		for _, tc := range endpoints {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", tc.endpoint)
				var stdout, stderr bytes.Buffer
				err := run(context.Background(), []string{"--sdk-stdio"}, strings.NewReader(requestFor(t, server.URL)), &stdout, &stderr, getenv)
				if err != nil {
					t.Fatalf("run() error = %v; invalid OTLP endpoint must fail open", err)
				}
				for _, text := range []string{stdout.String(), stderr.String()} {
					if strings.Contains(text, tc.canary) {
						t.Fatalf("output leaked OTLP secret %q: %s", tc.canary, text)
					}
				}
				var wire scopecursor.WireResult
				if err := json.Unmarshal(stdout.Bytes(), &wire); err != nil {
					t.Fatalf("stdout invalid JSON: %v", err)
				}
				if wire.State != sdk.ResultComplete || len(wire.Facts) == 0 || wire.Telemetry == nil {
					t.Fatalf("wire = state:%q facts:%d tel:%+v", wire.State, len(wire.Facts), wire.Telemetry)
				}
				records := assertAllStderrLinesCanonicalJSON(t, stderr.String())
				var sawInvalidOTLP bool
				for _, rec := range records {
					if rec["event"] == "oci_registry.telemetry" && rec["reason"] == "invalid_otlp_config" {
						sawInvalidOTLP = true
					}
				}
				if !sawInvalidOTLP {
					t.Fatalf("expected bounded invalid_otlp_config WARN, got:\n%s", stderr.String())
				}
			})
		}
	})

	t.Run("unreachable OTLP endpoint keeps stderr 100 percent canonical JSON", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
		var stdout, stderr bytes.Buffer
		err := run(context.Background(), []string{"--sdk-stdio"}, strings.NewReader(requestFor(t, server.URL)), &stdout, &stderr, getenv)
		if err != nil {
			t.Fatalf("run() error = %v; unreachable OTLP endpoint must be non-fatal", err)
		}
		var wire scopecursor.WireResult
		if err := json.Unmarshal(stdout.Bytes(), &wire); err != nil {
			t.Fatalf("stdout invalid JSON: %v", err)
		}
		if wire.State != sdk.ResultComplete || wire.Telemetry == nil {
			t.Fatalf("unexpected wire result: state=%q tel=%+v", wire.State, wire.Telemetry)
		}
		assertAllStderrLinesCanonicalJSON(t, stderr.String())
	})

	t.Run("canceled context flushes spans cleanly and logs canonical JSON", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sr := tracetest.NewSpanRecorder()
		var stdout, stderr bytes.Buffer
		err := runClaimWithOptions(ctx, []string{"--sdk-stdio"}, strings.NewReader(requestFor(t, server.URL)), &stdout, &stderr, getenv, claimOptions{
			now:                    time.Now,
			disableGlobalProviders: true,
			spanProcessor:          sr,
		})
		if err == nil {
			t.Fatal("expected error for canceled context")
		}
		if stdout.Len() != 0 {
			t.Fatalf("canceled claim wrote %q to stdout", stdout.String())
		}
		if len(sr.Ended()) < 2 {
			t.Fatalf("ended spans = %d, want claim and scan spans flushed via WithoutCancel", len(sr.Ended()))
		}
		assertAllStderrLinesCanonicalJSON(t, stderr.String())
	})
}

func TestSafeOTLPConfigAndClassifyRequestError(t *testing.T) {
	t.Parallel()

	envWith := func(vals map[string]string) func(string) string {
		return func(key string) string { return vals[key] }
	}
	if _, _, _, ok := safeOTLPConfig(envWith(map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318",
		"OTEL_EXPORTER_OTLP_PROTOCOL": "bogus",
	})); ok {
		t.Error("expected unsupported OTLP protocol to be rejected")
	}
	if _, _, _, ok := safeOTLPConfig(envWith(map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318\x00",
	})); ok {
		t.Error("expected control char in OTLP endpoint to be rejected")
	}
	if ep, proto, insec, ok := safeOTLPConfig(envWith(map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "127.0.0.1:4317",
		"OTEL_EXPORTER_OTLP_PROTOCOL": "grpc",
		"OTEL_EXPORTER_OTLP_INSECURE": "true",
	})); !ok || ep != "127.0.0.1:4317" || proto != "grpc" || !insec {
		t.Errorf("safeOTLPConfig(valid grpc) = (%q, %q, %v, %v)", ep, proto, insec, ok)
	}
	if got := classifyRequestError(nil); got != "invalid_request" {
		t.Errorf("classifyRequestError(nil) = %q", got)
	}
}
