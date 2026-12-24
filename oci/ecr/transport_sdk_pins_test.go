// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"

	"github.com/eshu-hq/eshu-sdk/collector/transport"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

// TestSafeAWSErrorUsesTheSharedTransientClassifier pins how a non-API AWS
// failure is classed through transport.IsTransientTransportError: a dropped
// connection retries, a certificate failure is terminal, and a cancelled or
// expired context error passes through unchanged for the caller to handle.
func TestSafeAWSErrorUsesTheSharedTransientClassifier(t *testing.T) {
	t.Parallel()

	reset := &url.Error{Op: "Post", URL: "https://sts.example.invalid", Err: &net.OpError{
		Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET),
	}}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"connection reset":    {reset, regfail.RegistryFailureRetryable},
		"unknown certificate": {x509.UnknownAuthorityError{}, regfail.RegistryFailureTerminal},
		"plain failure":       {errors.New("boom"), regfail.RegistryFailureTerminal},
	} {
		var failure regfail.RegistryFailure
		if err := safeAWSError(context.Background(), "sts", "assume_role", tc.err); !errors.As(err, &failure) || failure.Class != tc.want {
			t.Errorf("%s: safeAWSError() = %v, want class %q", name, err, tc.want)
		}
	}

	if err := safeAWSError(context.Background(), "sts", "assume_role", context.Canceled); !errors.Is(err, context.Canceled) {
		t.Errorf("safeAWSError(canceled) = %v, want context.Canceled passed through", err)
	}
	if err := safeAWSError(context.Background(), "sts", "assume_role", context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("safeAWSError(deadline) = %v, want context.DeadlineExceeded", err)
	}
}

// TestManifestDigestIntegrityErrorCarriesAnHTTPErrorCause pins the failure the
// digest guard returns: terminal, ECR-scoped, and carrying a
// transport.HTTPError that names the operation and wraps ErrDigestIntegrity so
// the scan fails closed.
func TestManifestDigestIntegrityErrorCarriesAnHTTPErrorCause(t *testing.T) {
	t.Parallel()

	err := manifestDigestIntegrityError("manifest digest mismatch")
	var failure regfail.RegistryFailure
	if !errors.As(err, &failure) || failure.Class != regfail.RegistryFailureTerminal {
		t.Fatalf("error = %v, want a terminal RegistryFailure", err)
	}
	var httpErr transport.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Provider != "ecr" || httpErr.Operation != "get_manifest" {
		t.Fatalf("error = %v, want a transport.HTTPError for ecr get_manifest", err)
	}
	if !errors.Is(err, distribution.ErrDigestIntegrity) {
		t.Fatalf("error = %v, want distribution.ErrDigestIntegrity on the chain", err)
	}
}
