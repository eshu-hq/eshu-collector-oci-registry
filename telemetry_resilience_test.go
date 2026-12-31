// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
	"github.com/eshu-hq/eshu-sdk/collector/scopecursor"
	"github.com/eshu-hq/eshu-sdk/collector/transport"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

type sdktraceReadOnlySpan = sdktrace.ReadOnlySpan

// TestCancelSafeCollectAndShutdownPreservesMetrics proves the cancel-safe
// telemetry flush invariant: even when
// the request context is canceled, context.WithoutCancel preserves recorded
// metrics through CollectTelemetry and flushes spans through Shutdown.
func TestCancelSafeCollectAndShutdownPreservesMetrics(t *testing.T) {
	t.Parallel()

	t.Run("context canceled right after scan still attaches Result.Telemetry", func(t *testing.T) {
		t.Parallel()
		ctx, rt, sr, _ := bootstrapTestTelemetry(t, nil)
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		inner := fullHandlerClient(t)
		cancelOnReferrers := &cancelAfterReferrersClient{
			RegistryClient: inner,
			cancel:         cancel,
		}
		h := instrumentedHandler(cancelOnReferrers, rt)
		res, _, err := h.HandleWithCursor(runCtx, Request{
			ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
			Claim:           handlerClaim(),
			Contract:        Contract(),
			Config:          handlerTargetConfig(),
		})
		if err != nil {
			t.Fatalf("HandleWithCursor() error = %v", err)
		}
		if runCtx.Err() == nil {
			t.Fatal("expected runCtx to be canceled by stub client")
		}
		if res.Telemetry == nil || len(res.Telemetry.Counters) == 0 || len(res.Telemetry.Histograms) == 0 {
			t.Fatalf("Result.Telemetry = %+v, want metrics preserved under canceled context", res.Telemetry)
		}
		if err := rt.Shutdown(context.WithoutCancel(runCtx)); err != nil {
			t.Fatalf("Shutdown(WithoutCancel) error = %v", err)
		}
		if len(sr.Ended()) < 2 {
			t.Fatalf("ended spans = %d, want claim and scan spans", len(sr.Ended()))
		}
	})

	t.Run("host cancellation mid-scan records canceled metric and Error spans", func(t *testing.T) {
		t.Parallel()
		ctx, rt, sr, logBuf := bootstrapTestTelemetry(t, nil)
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()

		h := instrumentedHandler(fullHandlerClient(t), rt)
		if _, _, err := h.HandleWithCursor(canceledCtx, Request{
			ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
			Claim:           handlerClaim(),
			Contract:        Contract(),
			Config:          handlerTargetConfig(),
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("HandleWithCursor(canceled) err = %v, want context.Canceled", err)
		}
		tel, err := rt.CollectTelemetry(context.WithoutCancel(canceledCtx))
		if err != nil {
			t.Fatalf("CollectTelemetry(WithoutCancel) error = %v", err)
		}
		if tel == nil || len(tel.Counters) == 0 {
			t.Fatalf("CollectTelemetry(WithoutCancel) = %+v, want canceled claim counter", tel)
		}
		var sawCanceled bool
		for _, c := range tel.Counters {
			if c.Name == MetricClaimsTotal && c.Labels["outcome"] == "canceled" && c.Labels["failure_class"] == regfail.RegistryFailureCanceled {
				sawCanceled = true
			}
		}
		if !sawCanceled {
			t.Fatalf("missing canceled claim counter in %+v", tel.Counters)
		}
		if err := rt.Shutdown(context.WithoutCancel(canceledCtx)); err != nil {
			t.Fatalf("Shutdown(WithoutCancel) error = %v", err)
		}
		var errSpans int
		for _, sp := range sr.Ended() {
			if sp.Status().Code == codes.Error && sp.Status().Description == regfail.RegistryFailureCanceled {
				errSpans++
			}
		}
		if errSpans < 2 {
			t.Fatalf("error spans = %d, want both claim and scan spans marked Error", errSpans)
		}
		assertValidCanonicalJSONLogs(t, logBuf.String())
	})
}

type cancelAfterReferrersClient struct {
	runtime.RegistryClient
	cancel context.CancelFunc
}

func (c *cancelAfterReferrersClient) ListReferrers(ctx context.Context, repo, digest string) (distribution.ReferrersResponse, error) {
	resp, err := c.RegistryClient.ListReferrers(ctx, repo, digest)
	c.cancel()
	return resp, err
}

// TestFailurePathsMarkSpansErrorAndRecordMetrics proves that failure paths
// mark spans Error and record live metrics across
// config failure, registry HTTP failure, budget exhaustion, and spent deadline.
func TestFailurePathsMarkSpansErrorAndRecordMetrics(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		client        runtime.RegistryClient
		mutateReq     func(*Request)
		wantClass     string
		wantScanError bool
	}{
		{
			name:   "invalid config",
			client: fullHandlerClient(t),
			mutateReq: func(req *Request) {
				req.Config["provider"] = "bogus-provider-CANARY"
			},
			wantClass: FailureInvalidConfig,
		},
		{
			name:   "bad fencing token",
			client: fullHandlerClient(t),
			mutateReq: func(req *Request) {
				req.Claim.FencingToken = "not-an-int-CANARY"
			},
			wantClass: FailureInvalidConfig,
		},
		{
			name:   "spent lease deadline",
			client: fullHandlerClient(t),
			mutateReq: func(req *Request) {
				req.Claim.Deadline = parityObservedAt.Add(-time.Minute)
			},
			wantClass: FailureClaimDeadline,
		},
		{
			name: "registry auth denied",
			client: &stubRegistryClient{pingErr: regfail.RegistryHTTPFailure("oci", "", "ping", 401, transport.HTTPError{
				Provider: "oci", StatusCode: 401, Message: "Unauthorized", Operation: "ping",
			})},
			wantClass:     regfail.RegistryFailureAuthDenied,
			wantScanError: true,
		},
		{
			name:   "record budget exceeded",
			client: fullHandlerClient(t),
			mutateReq: func(req *Request) {
				req.Config["limits"] = map[string]any{"max_records_per_claim": 1}
			},
			wantClass: FailureRecordBudget,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, rt, sr, logBuf := bootstrapTestTelemetry(t, nil)
			h := instrumentedHandler(tc.client, rt)
			req := Request{
				ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
				Claim:           handlerClaim(),
				Contract:        Contract(),
				Config:          handlerTargetConfig(),
			}
			if tc.mutateReq != nil {
				tc.mutateReq(&req)
			}
			res, update, err := h.HandleWithCursor(ctx, req)
			if err != nil {
				t.Fatalf("HandleWithCursor() error = %v", err)
			}
			if update != nil {
				t.Fatalf("failure returned cursor update %+v, want nil", update)
			}
			if res.Telemetry == nil || len(res.Telemetry.Counters) == 0 {
				t.Fatalf("failure Result.Telemetry = %+v, want live metrics", res.Telemetry)
			}
			if err := rt.Shutdown(context.WithoutCancel(ctx)); err != nil {
				t.Fatalf("Shutdown() error = %v", err)
			}
			if strings.Contains(logBuf.String(), "CANARY") {
				t.Fatalf("stderr leaked raw config input: %s", logBuf.String())
			}
			assertValidCanonicalJSONLogs(t, logBuf.String())

			var claimErr, scanErr bool
			for _, sp := range sr.Ended() {
				if sp.Name() == SpanClaim && sp.Status().Code == codes.Error && sp.Status().Description == tc.wantClass {
					claimErr = true
				}
				if sp.Name() == SpanScan && sp.Status().Code == codes.Error && sp.Status().Description == tc.wantClass {
					scanErr = true
				}
			}
			if !claimErr {
				t.Fatalf("claim span not marked Error(%q); ended=%+v", tc.wantClass, sr.Ended())
			}
			if tc.wantScanError && !scanErr {
				t.Fatalf("scan span not marked Error(%q)", tc.wantClass)
			}
		})
	}
}

// TestClosedSetAllowlistsCollapseUnknownAndHostileValues proves the
// bounded-cardinality allowlist invariant:
// every closed-set normalizer collapses unknown or hostile strings to a fixed
// closed token.
func TestClosedSetAllowlistsCollapseUnknownAndHostileValues(t *testing.T) {
	t.Parallel()

	hostile := "https://user:ghp_SECRET1234567890@ghcr.io/org/repo:v1"
	if got := closedProvider(oci.Provider(hostile)); got != "unknown" {
		t.Errorf("closedProvider(hostile) = %q, want unknown", got)
	}
	if got := closedOutcome(hostile); got != "error" {
		t.Errorf("closedOutcome(hostile) = %q, want error", got)
	}
	if got := closedFailureClass(hostile); got != "other" {
		t.Errorf("closedFailureClass(hostile) = %q, want other", got)
	}
	if got := closedFactKind(hostile); got != "other" {
		t.Errorf("closedFactKind(hostile) = %q, want other", got)
	}
	if got := closedCursorDecision(scopecursor.Decision(hostile)); got != "other" {
		t.Errorf("closedCursorDecision(hostile) = %q, want other", got)
	}
	if got := closedCursorReason(hostile); got != "other" {
		t.Errorf("closedCursorReason(hostile) = %q, want other", got)
	}
	if got := closedTLSMode(transport.TLSMode(hostile)); got != "unknown" {
		t.Errorf("closedTLSMode(hostile) = %q, want unknown", got)
	}
	if got := closedTelemetryWarnReason(hostile); got != "other" {
		t.Errorf("closedTelemetryWarnReason(hostile) = %q, want other", got)
	}
	if got := closedConfigFailureReason(errors.New(hostile)); got != FailureInvalidConfig {
		t.Errorf("closedConfigFailureReason(hostile) = %q, want %q", got, FailureInvalidConfig)
	}
	if closedProvider(oci.ProviderECR) != "ecr" || closedProvider(oci.ProviderGoogleArtifactRegistry) != "google_artifact_registry" ||
		closedProvider(oci.ProviderAzureContainerRegistry) != "azure_container_registry" || closedProvider(oci.ProviderHarbor) != "harbor" ||
		closedProvider(oci.ProviderJFrog) != "jfrog" {
		t.Error("valid providers did not pass through closedProvider")
	}
	if closedScanMode(true) != "discovery" || closedScanMode(false) != "single_repo" {
		t.Error("closedScanMode returned unexpected token")
	}
	if closedTLSMode(transport.TLSModeSystem) != "system_roots" || closedTLSMode(transport.TLSModeCustomCA) != "custom_ca" ||
		closedTLSMode(transport.TLSModeInsecureSkipVerify) != "insecure_skip_verify" {
		t.Error("closedTLSMode did not preserve valid modes")
	}
}
