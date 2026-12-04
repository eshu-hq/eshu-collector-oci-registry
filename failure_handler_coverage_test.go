// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	awsecr "github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/ecr"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

// TestClassifyFailureCarriesProviderOperation proves an HTTP failure without
// its own operation token inherits the nested provider operation.
func TestClassifyFailureCarriesProviderOperation(t *testing.T) {
	t.Parallel()

	err := httpx.HTTPError{
		StatusCode: 500,
		Cause:      httpx.HTTPError{StatusCode: 500, Operation: "GetManifest"},
	}
	got := classifyFailure(context.Background(), err)
	if got.Class != regfail.RegistryFailureRetryable {
		t.Fatalf("Class = %q, want retryable", got.Class)
	}
	// Operation tokens are sanitized to lowercase by the provider failure.
	if got.Operation != "getmanifest" {
		t.Fatalf("Operation = %q, want the carried operation", got.Operation)
	}
	if got.Terminal {
		t.Fatal("Terminal = true, want retryable")
	}
}

// TestClassifyFailureMapsRegistryFailures proves the registry-failure branch:
// an empty class defaults to terminal, a named retryable class retries, and
// a rate-limited failure keeps its retry guidance.
func TestClassifyFailureMapsRegistryFailures(t *testing.T) {
	t.Parallel()

	terminal := classifyFailure(context.Background(), regfail.RegistryFailure{Cause: errors.New("boom")})
	if terminal.Class != regfail.RegistryFailureTerminal || !terminal.Terminal {
		t.Fatalf("terminal = %+v, want the default terminal failure", terminal)
	}
	retryable := classifyFailure(context.Background(), regfail.RegistryFailure{
		Class: regfail.RegistryFailureRetryable,
		Cause: errors.New("boom"),
	})
	if retryable.Class != regfail.RegistryFailureRetryable || retryable.Terminal {
		t.Fatalf("retryable = %+v, want a non-terminal retryable failure", retryable)
	}
	rateLimited := classifyFailure(context.Background(), regfail.RegistryFailure{
		Class: regfail.RegistryFailureRateLimited,
		Cause: errors.New("boom"),
	})
	if rateLimited.Terminal {
		t.Fatalf("rateLimited = %+v, want a non-terminal failure", rateLimited)
	}
	if got := retryAfterSeconds(rateLimited); got != 60 {
		t.Fatalf("retryAfterSeconds() = %d, want the rate-limit default 60", got)
	}
	fromDetails := classifyFailure(context.Background(), regfail.RegistryFailure{
		Class:   regfail.RegistryFailureAuthDenied,
		Details: "provider=ecr operation=assume_role",
	})
	if fromDetails.Operation != "assume_role" || !fromDetails.Terminal {
		t.Fatalf("fromDetails = %+v, want terminal operation=assume_role", fromDetails)
	}
}

// TestClassifyFailureMapsTransportAndPlainErrors proves transient transport
// errors retry while plain errors fail terminal.
func TestClassifyFailureMapsTransportAndPlainErrors(t *testing.T) {
	t.Parallel()

	if got := classifyFailure(context.Background(), io.ErrUnexpectedEOF); got.Class != regfail.RegistryFailureRetryable {
		t.Fatalf("Class = %q, want retryable", got.Class)
	}
	if got := classifyFailure(context.Background(), errors.New("boom")); !got.Terminal {
		t.Fatalf("plain = %+v, want a terminal failure", got)
	}
	if got := retryAfterSeconds(Failure{RetryAfter: 1500 * time.Millisecond}); got != 2 {
		t.Fatalf("retryAfterSeconds() = %d, want the ceiling 2", got)
	}
	if got := retryAfterSeconds(Failure{}); got != 30 {
		t.Fatalf("retryAfterSeconds() = %d, want the default 30", got)
	}
	if got := latencyMillis(1500 * time.Microsecond); got != 1 {
		t.Fatalf("latencyMillis() = %d, want 1", got)
	}
	if got := latencyMillis(0); got != 0 {
		t.Fatalf("latencyMillis() = %d, want 0", got)
	}
}

// TestHandlerClockAndEnvDefaults proves the zero-value handler reads the
// process clock and environment.
func TestHandlerClockAndEnvDefaults(t *testing.T) {
	t.Setenv("ESHU_OCI_CLUSTER1_PROBE", "probe-value")

	var h Handler
	if h.now().IsZero() {
		t.Fatal("now() is zero, want the process clock")
	}
	if got := h.getenv("ESHU_OCI_CLUSTER1_PROBE"); got != "probe-value" {
		t.Fatalf("getenv() = %q, want the process value", got)
	}
}

// TestClampedDeadlineTimeoutBoundsWork proves the lease clamp: no deadline
// keeps the full budget, a spent lease stops work, and a near deadline
// clamps below the budget.
func TestClampedDeadlineTimeoutBoundsWork(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	budget := 5 * time.Minute
	if got, ok := clampedDeadlineTimeout(now, time.Time{}, budget); !ok || got != budget {
		t.Fatalf("zero deadline = %v, %v, want the full budget", got, ok)
	}
	if _, ok := clampedDeadlineTimeout(now, now.Add(-time.Second), budget); ok {
		t.Fatal("spent lease is bounded, want it to stop work")
	}
	got, ok := clampedDeadlineTimeout(now, now.Add(10*time.Second), budget)
	if !ok || got >= budget || got <= 0 {
		t.Fatalf("near deadline = %v, %v, want a positive clamp below budget", got, ok)
	}
}

// TestHandleRejectsBadFencingToken proves a non-integer fencing token fails
// terminal before any provider call.
func TestHandleRejectsBadFencingToken(t *testing.T) {
	t.Parallel()

	claim := handlerClaim()
	claim.FencingToken = "abc"
	result, err := handlerWith(fullHandlerClient(t)).Handle(context.Background(), Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           claim,
		Contract:        Contract(),
		Config:          handlerTargetConfig(),
	})
	if err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	if result.State != sdk.ResultTerminal || result.Statuses[0].FailureClass != FailureInvalidConfig {
		t.Fatalf("result = %+v, want terminal invalid_config", result)
	}
}

// TestHandleServesWithNilClientFactory proves the zero-value factory path:
// with no injected client the handler builds the default factory, whose
// client-construction failure maps to a fact-free failure instead of a
// panic. ECR with an unloadable shared config fails inside client
// construction, so the test never touches the network. (A registry-host
// override cannot serve this purpose: the dockerhub adapter dials its
// pinned base URL regardless of the target registry.)
func TestHandleServesWithNilClientFactory(t *testing.T) {
	pinAWSEnv(t, "")
	// A directory where the SDK expects an INI file fails shared-config
	// loading deterministically.
	t.Setenv("AWS_CONFIG_FILE", t.TempDir())

	mapped, err := mapTarget(targetJSON{
		Provider:   "ecr",
		RegistryID: "123456789012",
		Region:     "us-east-1",
		Repository: "team/api",
		SourceURI:  "urn:test:ecr-factory",
	}, blankGetenv)
	if err != nil {
		t.Fatalf("mapTarget() error = %v", err)
	}
	scope, err := scopeIDFor(mapped)
	if err != nil {
		t.Fatalf("scopeIDFor() error = %v", err)
	}
	claim := handlerClaim()
	claim.Scope.ID = scope
	config := map[string]any{
		"provider":    "ecr",
		"registry_id": "123456789012",
		"region":      "us-east-1",
		"repository":  "team/api",
		"source_uri":  "urn:test:ecr-factory",
	}

	var handler Handler
	result, err := handler.Handle(context.Background(), Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           claim,
		Contract:        Contract(),
		Config:          config,
	})
	if err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	if len(result.Facts) != 0 {
		t.Fatal("failure result carries facts")
	}
	if result.State != sdk.ResultRetryable && result.State != sdk.ResultTerminal {
		t.Fatalf("State = %q, want a failure state", result.State)
	}
}

// TestCompleteResultFallsBackToStarted proves a scan generation without an
// observed timestamp commits under the claim start time.
func TestCompleteResultFallsBackToStarted(t *testing.T) {
	t.Parallel()

	var handler Handler
	started := time.Now().UTC()
	result := handler.completeResult(handlerClaim(), runtime.ScanResult{}, started, DefaultResourceUse())
	if result.State != sdk.ResultComplete {
		t.Fatalf("State = %q, want complete", result.State)
	}
	if !result.Generation.ObservedAt.Equal(started) {
		t.Fatalf("ObservedAt = %v, want the claim start %v", result.Generation.ObservedAt, started)
	}
}

// TestHandlerEmitWritesLogLines proves the stderr diagnostic path encodes
// one JSON line per event.
func TestHandlerEmitWritesLogLines(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	handler := Handler{Log: &buf}
	handler.emit(logLine{Event: "oci_registry.claim", Outcome: "failure"})
	line := strings.TrimSpace(buf.String())
	if !strings.HasPrefix(line, "{") || !strings.Contains(line, "oci_registry.claim") {
		t.Fatalf("emit() wrote %q, want one JSON log line", line)
	}
}

type stubBatchGetImageFailureAPI struct {
	code ecrtypes.ImageFailureCode
}

func (s stubBatchGetImageFailureAPI) BatchGetImage(
	_ context.Context,
	_ *awsecr.BatchGetImageInput,
	_ ...func(*awsecr.Options),
) (*awsecr.BatchGetImageOutput, error) {
	return &awsecr.BatchGetImageOutput{
		Failures: []ecrtypes.ImageFailure{{
			FailureCode:   s.code,
			FailureReason: awsv2.String("upstream failure for secret-repo-123456789012"),
		}},
	}, nil
}

// TestClassifyFailureAndHandlerMapECRUpstreamFailures proves ECR pull-through
// cache failure codes from BatchGetImage map end-to-end through classifyFailure
// and Handler.Handle to the expected retryability, failure class, and HTTP status.
func TestClassifyFailureAndHandlerMapECRUpstreamFailures(t *testing.T) {
	base, err := ecr.NewDistributionClient("123456789012.dkr.ecr.us-east-1.amazonaws.com", "AWS", "secret", nil)
	if err != nil {
		t.Fatalf("NewDistributionClient() error = %v", err)
	}

	cases := []struct {
		name           string
		code           ecrtypes.ImageFailureCode
		wantClass      string
		wantHTTPStatus int
		wantTerminal   bool
		wantState      sdk.ResultState
		wantRetryAfter int
	}{
		{
			name:           "UpstreamTooManyRequests retries as rate limited",
			code:           ecrtypes.ImageFailureCodeUpstreamTooManyRequests,
			wantClass:      regfail.RegistryFailureRateLimited,
			wantHTTPStatus: http.StatusTooManyRequests,
			wantTerminal:   false,
			wantState:      sdk.ResultRetryable,
			wantRetryAfter: defaultRateLimitRetryAfterSeconds,
		},
		{
			name:           "UpstreamUnavailable retries as retryable failure",
			code:           ecrtypes.ImageFailureCodeUpstreamUnavailable,
			wantClass:      regfail.RegistryFailureRetryable,
			wantHTTPStatus: http.StatusServiceUnavailable,
			wantTerminal:   false,
			wantState:      sdk.ResultRetryable,
			wantRetryAfter: defaultRetryAfterSeconds,
		},
		{
			name:           "UpstreamAccessDenied fails terminal as auth denied",
			code:           ecrtypes.ImageFailureCodeUpstreamAccessDenied,
			wantClass:      regfail.RegistryFailureAuthDenied,
			wantHTTPStatus: http.StatusForbidden,
			wantTerminal:   true,
			wantState:      sdk.ResultTerminal,
			wantRetryAfter: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, err := ecr.NewManifestClient(base, stubBatchGetImageFailureAPI{code: tc.code}, "123456789012")
			if err != nil {
				t.Fatalf("NewManifestClient() error = %v", err)
			}
			_, manifestErr := client.GetManifest(context.Background(), "team/api", "v1.0.0")
			if manifestErr == nil {
				t.Fatal("GetManifest() error = nil, want failure")
			}

			got := classifyFailure(context.Background(), manifestErr)
			if got.Class != tc.wantClass {
				t.Fatalf("classifyFailure().Class = %q, want %q", got.Class, tc.wantClass)
			}
			if got.HTTPStatus != tc.wantHTTPStatus {
				t.Fatalf("classifyFailure().HTTPStatus = %d, want %d", got.HTTPStatus, tc.wantHTTPStatus)
			}
			if got.Operation != "batch_get_image" {
				t.Fatalf("classifyFailure().Operation = %q, want batch_get_image", got.Operation)
			}
			if got.Terminal != tc.wantTerminal {
				t.Fatalf("classifyFailure().Terminal = %t, want %t", got.Terminal, tc.wantTerminal)
			}

			distServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v2/":
					w.WriteHeader(http.StatusOK)
				case "/v2/team/api/tags/list":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"name":"team/api","tags":["v1.0.0"]}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(distServer.Close)

			ecrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				switch r.Header.Get("X-Amz-Target") {
				case "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken":
					_, _ = w.Write([]byte(ecrSuccessBody(t)))
				case "AmazonEC2ContainerRegistry_V20150921.BatchGetImage":
					body, _ := json.Marshal(map[string]any{
						"failures": []map[string]any{{
							"failureCode":   string(tc.code),
							"failureReason": "upstream error for secret-repo-123456789012",
						}},
					})
					_, _ = w.Write(body)
				default:
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			t.Cleanup(ecrServer.Close)
			pinAWSEnv(t, ecrServer.URL)

			claim := handlerClaim()
			claim.Scope.ID = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api"
			claim.GenerationID = "generation-ecr-upstream-failure-" + strings.ToLower(string(tc.code))

			h := Handler{
				Now:       func() time.Time { return parityObservedAt },
				NewClient: providerFactory{httpClient: routingHTTPClientForServer(t, distServer)},
			}
			res, err := h.Handle(context.Background(), Request{
				ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
				Claim:           claim,
				Contract:        Contract(),
				Config: map[string]any{
					"provider":   "ecr",
					"registry":   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
					"region":     "us-east-1",
					"repository": "team/api",
					"tag_limit":  10,
					"visibility": "private",
					"auth_mode":  "credentialed",
					"source_uri": "https://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api",
				},
			})
			if err != nil {
				t.Fatalf("Handle() error = %v", err)
			}
			if res.State != tc.wantState {
				t.Fatalf("Handle().State = %q, want %q", res.State, tc.wantState)
			}
			if len(res.Facts) != 0 {
				t.Fatalf("Handle().Facts len = %d, want 0", len(res.Facts))
			}
			if len(res.Statuses) != 1 {
				t.Fatalf("Handle().Statuses len = %d, want 1", len(res.Statuses))
			}
			if res.Statuses[0].FailureClass != tc.wantClass {
				t.Fatalf("Status.FailureClass = %q, want %q", res.Statuses[0].FailureClass, tc.wantClass)
			}
			if res.Statuses[0].RetryAfterSeconds != tc.wantRetryAfter {
				t.Fatalf("Status.RetryAfterSeconds = %d, want %d", res.Statuses[0].RetryAfterSeconds, tc.wantRetryAfter)
			}
		})
	}
}
