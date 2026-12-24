// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-sdk/collector/transport"
)

// TestOCIStatusPolicyMatchesTheCopiedClassifier pins ociStatusPolicy on the
// shared transport.StatusPolicy to the decisions the copied internal/httpx
// made. A 3xx stays retryable: this collector follows same-origin redirects
// itself and does not opt into TerminalRedirects.
func TestOCIStatusPolicyMatchesTheCopiedClassifier(t *testing.T) {
	t.Parallel()

	for status, want := range map[int]struct {
		class    transport.FailureClass
		terminal bool
	}{
		401: {transport.FailureAuthDenied, true},
		403: {transport.FailureAuthDenied, true},
		404: {transport.FailureNotFound, true},
		410: {transport.FailureTerminal, true},
		400: {transport.FailureTerminal, true},
		422: {transport.FailureTerminal, true},
		408: {transport.FailureRateLimited, false},
		409: {transport.FailureRateLimited, false},
		425: {transport.FailureRateLimited, false},
		429: {transport.FailureRateLimited, false},
		500: {transport.FailureRetryable, false},
		503: {transport.FailureRetryable, false},
		302: {transport.FailureRetryable, false},
		0:   {transport.FailureRetryable, false},
	} {
		got := ociStatusPolicy.ClassifyStatus(status)
		if got.Class != want.class || got.Terminal != want.terminal {
			t.Errorf("ClassifyStatus(%d) = %+v, want %s terminal=%t", status, got, want.class, want.terminal)
		}
	}
}

// TestSDKProviderFailureKeepsOperationRetryAfterAndStaysBounded pins the
// failure built from a wrapped throttle response: class, retry guidance,
// sanitized operation token, status, and an Error text that omits the cause.
func TestSDKProviderFailureKeepsOperationRetryAfterAndStaysBounded(t *testing.T) {
	t.Parallel()

	httpErr := transport.HTTPError{Provider: "oci", StatusCode: http.StatusTooManyRequests, RetryAfter: 9 * time.Second, Operation: "Get Manifest/../x"}
	failure := transport.ClassifyProviderFailure("oci", fmt.Errorf("outer secret-token: %w", httpErr), ociStatusPolicy, transport.FailureRetryable)
	if failure.FailureClass() != "rate_limited" || failure.TerminalFailure() || failure.RetryAfterDelay() != 9*time.Second {
		t.Fatalf("failure = %+v", failure)
	}
	if failure.FailureOperation() != "get_manifest____x" || failure.FailureStatusCode() != http.StatusTooManyRequests {
		t.Fatalf("operation/status = %q/%d", failure.FailureOperation(), failure.FailureStatusCode())
	}
	if strings.Contains(failure.Error(), "secret-token") {
		t.Fatalf("Error() leaks the cause chain: %q", failure.Error())
	}
	oversized := transport.ClassifyProviderFailure("oci", fmt.Errorf("read: %w", transport.ErrResponseTooLarge), ociStatusPolicy, transport.FailureRetryable)
	if oversized.FailureClass() != "terminal" || !oversized.TerminalFailure() {
		t.Fatalf("oversized body classified %+v, want terminal", oversized)
	}
}
