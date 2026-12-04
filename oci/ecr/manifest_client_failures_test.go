// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	awsecr "github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/smithy-go"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
)

func failureOutput(code ecrtypes.ImageFailureCode, reason string) *awsecr.BatchGetImageOutput {
	return &awsecr.BatchGetImageOutput{
		Failures: []ecrtypes.ImageFailure{{
			FailureCode:   code,
			FailureReason: awsv2.String(reason),
		}},
	}
}

func TestManifestClientFailureMappingsAndRedaction(t *testing.T) {
	t.Parallel()

	base, err := NewDistributionClient("123456789012.dkr.ecr.us-east-1.amazonaws.com", "AWS", "secret", nil)
	if err != nil {
		t.Fatalf("NewDistributionClient() error = %v", err)
	}

	cases := []struct {
		name          string
		output        *awsecr.BatchGetImageOutput
		wantClass     string
		wantStatus    int
		wantRetryable bool
	}{
		{
			name:       "ImageNotFound",
			output:     failureOutput(ecrtypes.ImageFailureCodeImageNotFound, "Requested image not found in secret-repo-123456789012 tag secret-tag"),
			wantClass:  regfail.RegistryFailureNotFound,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "InvalidImageTag",
			output:     failureOutput(ecrtypes.ImageFailureCodeInvalidImageTag, "secret-tag invalid in secret-repo-123456789012"),
			wantClass:  regfail.RegistryFailureTerminal,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "InvalidImageDigest",
			output:     failureOutput(ecrtypes.ImageFailureCodeInvalidImageDigest, "bad digest secret-digest"),
			wantClass:  regfail.RegistryFailureTerminal,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "MissingDigestAndTag",
			output:     failureOutput(ecrtypes.ImageFailureCodeMissingDigestAndTag, "missing in secret-repo-123456789012"),
			wantClass:  regfail.RegistryFailureTerminal,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "ImageTagDoesNotMatchDigest",
			output:     failureOutput(ecrtypes.ImageFailureCodeImageTagDoesNotMatchDigest, "mismatch secret-digest"),
			wantClass:  regfail.RegistryFailureTerminal,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "ImageReferencedByManifestList",
			output:     failureOutput(ecrtypes.ImageFailureCodeImageReferencedByManifestList, "referenced secret-digest"),
			wantClass:  regfail.RegistryFailureTerminal,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "KmsError",
			output:     failureOutput(ecrtypes.ImageFailureCodeKmsError, "arn:aws:kms:us-east-1:123456789012:key/secret-key denied"),
			wantClass:  regfail.RegistryFailureAuthDenied,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "UpstreamAccessDenied",
			output:     failureOutput(ecrtypes.ImageFailureCodeUpstreamAccessDenied, "upstream secret-upstream.example.com denied pull-through for secret-repo-123456789012"),
			wantClass:  regfail.RegistryFailureAuthDenied,
			wantStatus: http.StatusForbidden,
		},
		{
			name:          "UpstreamTooManyRequests",
			output:        failureOutput(ecrtypes.ImageFailureCodeUpstreamTooManyRequests, "upstream secret-upstream.example.com rate limited secret-repo-123456789012 tag secret-tag"),
			wantClass:     regfail.RegistryFailureRateLimited,
			wantStatus:    http.StatusTooManyRequests,
			wantRetryable: true,
		},
		{
			name:          "UpstreamUnavailable",
			output:        failureOutput(ecrtypes.ImageFailureCodeUpstreamUnavailable, "upstream secret-upstream.example.com unavailable for secret-repo-123456789012"),
			wantClass:     regfail.RegistryFailureRetryable,
			wantStatus:    http.StatusServiceUnavailable,
			wantRetryable: true,
		},
		{
			name:       "default unknown failure code",
			output:     failureOutput(ecrtypes.ImageFailureCodeImageInaccessible, "inaccessible secret-repo-123456789012"),
			wantClass:  regfail.RegistryFailureTerminal,
			wantStatus: 0,
		},
		{
			name:       "empty images and empty failures",
			output:     &awsecr.BatchGetImageOutput{},
			wantClass:  regfail.RegistryFailureNotFound,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "nil output",
			output:     nil,
			wantClass:  regfail.RegistryFailureNotFound,
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, err := NewManifestClient(base, &fakeBatchGetImageAPI{output: tc.output}, "123456789012")
			if err != nil {
				t.Fatalf("NewManifestClient() error = %v", err)
			}
			_, err = client.GetManifest(context.Background(), "secret-repo-123456789012", "secret-tag")
			if err == nil {
				t.Fatal("GetManifest() error = nil, want failure")
			}

			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) {
				t.Fatalf("error = %T (%v), want RegistryFailure", err, err)
			}
			if regErr.FailureClass() != tc.wantClass {
				t.Fatalf("FailureClass() = %q, want %q", regErr.FailureClass(), tc.wantClass)
			}
			if !strings.Contains(regErr.FailureDetails(), "operation=batch_get_image") {
				t.Fatalf("FailureDetails() = %q, want operation=batch_get_image", regErr.FailureDetails())
			}

			var httpErr httpx.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want wrapped httpx.HTTPError", err)
			}
			if httpErr.StatusCode != tc.wantStatus {
				t.Fatalf("StatusCode = %d, want %d", httpErr.StatusCode, tc.wantStatus)
			}
			if httpErr.Operation != "batch_get_image" {
				t.Fatalf("Operation = %q, want batch_get_image", httpErr.Operation)
			}
			if tc.wantStatus > 0 {
				wantStatusToken := fmt.Sprintf("status_code=%d", tc.wantStatus)
				if !strings.Contains(regErr.FailureDetails(), wantStatusToken) {
					t.Fatalf("FailureDetails() = %q, want %q", regErr.FailureDetails(), wantStatusToken)
				}
				if gotClass := regfail.RegistryFailureClassForHTTPStatus(httpErr.StatusCode); gotClass != tc.wantClass {
					t.Fatalf("RegistryFailureClassForHTTPStatus(%d) = %q, want %q", httpErr.StatusCode, gotClass, tc.wantClass)
				}
			}
			gotRetryable := regErr.FailureClass() == regfail.RegistryFailureRateLimited ||
				regErr.FailureClass() == regfail.RegistryFailureRetryable
			if gotRetryable != tc.wantRetryable {
				t.Fatalf("retryable(%q) = %t, want %t", regErr.FailureClass(), gotRetryable, tc.wantRetryable)
			}

			combined := err.Error() + " " + regErr.FailureDetails()
			for _, leaked := range []string{"secret-repo", "secret-tag", "secret-digest", "secret-key", "secret-upstream", "123456789012"} {
				if strings.Contains(combined, leaked) {
					t.Fatalf("error %q leaked %q", combined, leaked)
				}
			}
		})
	}
}

func TestManifestClientAWSErrorClassificationAndRedaction(t *testing.T) {
	t.Parallel()

	base, err := NewDistributionClient("123456789012.dkr.ecr.us-east-1.amazonaws.com", "AWS", "secret", nil)
	if err != nil {
		t.Fatalf("NewDistributionClient() error = %v", err)
	}

	cases := []struct {
		name      string
		err       error
		wantClass string
	}{
		{
			name: "access denied",
			err: &smithy.GenericAPIError{
				Code:    "AccessDeniedException",
				Message: "User arn:aws:iam::123456789012:role/secret-role is not authorized",
				Fault:   smithy.FaultClient,
			},
			wantClass: regfail.RegistryFailureAuthDenied,
		},
		{
			name: "repository not found",
			err: &smithy.GenericAPIError{
				Code:    "RepositoryNotFoundException",
				Message: "The repository secret-repo in account 123456789012 does not exist",
				Fault:   smithy.FaultClient,
			},
			wantClass: regfail.RegistryFailureNotFound,
		},
		{
			name: "throttled",
			err: &smithy.GenericAPIError{
				Code:    "ThrottlingException",
				Message: "rate exceeded for 123456789012",
				Fault:   smithy.FaultClient,
			},
			wantClass: regfail.RegistryFailureRateLimited,
		},
		{
			name:      "transient transport",
			err:       io.ErrUnexpectedEOF,
			wantClass: regfail.RegistryFailureRetryable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, err := NewManifestClient(base, &fakeBatchGetImageAPI{err: tc.err}, "123456789012")
			if err != nil {
				t.Fatalf("NewManifestClient() error = %v", err)
			}
			_, err = client.GetManifest(context.Background(), "secret-repo", "v1")
			if err == nil {
				t.Fatal("GetManifest() error = nil, want classified AWS failure")
			}
			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) {
				t.Fatalf("error = %T (%v), want RegistryFailure", err, err)
			}
			if regErr.FailureClass() != tc.wantClass {
				t.Fatalf("FailureClass() = %q, want %q", regErr.FailureClass(), tc.wantClass)
			}
			if !strings.Contains(regErr.FailureDetails(), "operation=batch_get_image") {
				t.Fatalf("FailureDetails() = %q, want operation=batch_get_image", regErr.FailureDetails())
			}
			for _, leaked := range []string{"secret-role", "secret-repo", "123456789012"} {
				if strings.Contains(err.Error(), leaked) {
					t.Fatalf("error %q leaked %q", err.Error(), leaked)
				}
			}
		})
	}

	// Context cancellation passes through unchanged.
	client, err := NewManifestClient(base, &fakeBatchGetImageAPI{err: context.Canceled}, "123456789012")
	if err != nil {
		t.Fatalf("NewManifestClient() error = %v", err)
	}
	if _, err := client.GetManifest(context.Background(), "team/api", "v1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetManifest(canceled) error = %v, want context.Canceled", err)
	}
}
