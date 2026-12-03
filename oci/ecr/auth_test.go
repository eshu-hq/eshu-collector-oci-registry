// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"testing"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/smithy-go"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
)

type fakeAuthorizationTokenAPI struct {
	t           *testing.T
	output      *ecr.GetAuthorizationTokenOutput
	err         error
	calledCount int
}

func (f *fakeAuthorizationTokenAPI) GetAuthorizationToken(
	_ context.Context,
	input *ecr.GetAuthorizationTokenInput,
	_ ...func(*ecr.Options),
) (*ecr.GetAuthorizationTokenOutput, error) {
	f.calledCount++
	if input == nil {
		f.t.Fatal("input is nil")
	}
	return f.output, f.err
}

func TestGetDistributionCredentialsDecodesAuthorizationToken(t *testing.T) {
	t.Parallel()

	token := base64.StdEncoding.EncodeToString([]byte("AWS:secret-password"))
	client := &fakeAuthorizationTokenAPI{
		t: t,
		output: &ecr.GetAuthorizationTokenOutput{
			AuthorizationData: []types.AuthorizationData{{
				AuthorizationToken: awsv2.String(token),
				ProxyEndpoint:      awsv2.String("https://123456789012.dkr.ecr.us-east-1.amazonaws.com/"),
			}},
		},
	}

	credentials, err := GetDistributionCredentials(context.Background(), client)
	if err != nil {
		t.Fatalf("GetDistributionCredentials() error = %v", err)
	}
	if credentials.Username != "AWS" || credentials.Password != "secret-password" {
		t.Fatalf("credentials = %#v, want AWS basic auth", credentials)
	}
	if credentials.ProxyEndpoint != "https://123456789012.dkr.ecr.us-east-1.amazonaws.com" {
		t.Fatalf("ProxyEndpoint = %q", credentials.ProxyEndpoint)
	}
	if client.calledCount != 1 {
		t.Fatalf("calledCount = %d, want 1", client.calledCount)
	}
}

func TestGetDistributionCredentialsRequiresAuthorizationData(t *testing.T) {
	t.Parallel()

	_, err := GetDistributionCredentials(context.Background(), &fakeAuthorizationTokenAPI{
		t:      t,
		output: &ecr.GetAuthorizationTokenOutput{},
	})
	if err == nil {
		t.Fatal("GetDistributionCredentials() error = nil")
	}
}

func TestSafeAuthorizationErrorDoesNotLeakRequestDetails(t *testing.T) {
	t.Parallel()

	err := safeAWSError(context.Background(), "ecr", "get_authorization_token", errors.New("POST https://api.ecr.us-east-1.amazonaws.com secret account details"))
	if err == nil {
		t.Fatal("safeAWSError() = nil")
	}
	for _, leaked := range []string{"https://api.ecr.us-east-1.amazonaws.com", "secret account"} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("safe error = %q, leaked %q", err.Error(), leaked)
		}
	}
}

func TestSafeAuthorizationErrorPreservesContext(t *testing.T) {
	t.Parallel()

	if !errors.Is(safeAWSError(context.Background(), "ecr", "get_authorization_token", context.DeadlineExceeded), context.DeadlineExceeded) {
		t.Fatal("safeAWSError(context.DeadlineExceeded) did not preserve context error")
	}
}

func TestSafeAuthorizationErrorKeepsAPICode(t *testing.T) {
	t.Parallel()

	err := safeAWSError(context.Background(), "ecr", "get_authorization_token", &smithy.GenericAPIError{
		Code:    "AccessDeniedException",
		Message: "nope",
		Fault:   smithy.FaultClient,
	})
	if err == nil || !strings.Contains(err.Error(), "AccessDeniedException") {
		t.Fatalf("safeAWSError() = %v, want API code", err)
	}
}

func TestGetDistributionCredentialsClassifiesAWSErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		err       error
		wantClass string
		wantText  string
	}{
		{
			name:      "throttling classifies as rate_limited",
			err:       &smithy.GenericAPIError{Code: "ThrottlingException", Message: "slow down secret-token", Fault: smithy.FaultClient},
			wantClass: regfail.RegistryFailureRateLimited,
			wantText:  "ThrottlingException",
		},
		{
			name:      "access denied classifies as auth_denied",
			err:       &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "denied secret-token", Fault: smithy.FaultClient},
			wantClass: regfail.RegistryFailureAuthDenied,
			wantText:  "AccessDeniedException",
		},
		{
			name:      "transient transport error classifies as retryable",
			err:       io.ErrUnexpectedEOF,
			wantClass: regfail.RegistryFailureRetryable,
			wantText:  "aws ecr get_authorization_token request failed",
		},
		{
			name:      "opaque error classifies as terminal without leaking details",
			err:       errors.New("POST https://api.ecr.us-east-1.amazonaws.com secret-token"),
			wantClass: regfail.RegistryFailureTerminal,
			wantText:  "aws ecr get_authorization_token request failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := GetDistributionCredentials(context.Background(), &fakeAuthorizationTokenAPI{
				t:   t,
				err: tc.err,
			})
			if err == nil {
				t.Fatal("GetDistributionCredentials() error = nil")
			}
			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) {
				t.Fatalf("error = %T (%v), want RegistryFailure", err, err)
			}
			if regErr.FailureClass() != tc.wantClass {
				t.Fatalf("FailureClass() = %q, want %q", regErr.FailureClass(), tc.wantClass)
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantText)
			}
			if strings.Contains(err.Error(), "secret-token") {
				t.Fatalf("error %q leaked raw details", err.Error())
			}
		})
	}
}
