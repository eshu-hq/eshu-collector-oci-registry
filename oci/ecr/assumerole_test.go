// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
)

type fakeAssumeRoleClient struct {
	calls     int
	lastInput *sts.AssumeRoleInput
	output    *sts.AssumeRoleOutput
	err       error
}

func (f *fakeAssumeRoleClient) AssumeRole(
	_ context.Context,
	params *sts.AssumeRoleInput,
	_ ...func(*sts.Options),
) (*sts.AssumeRoleOutput, error) {
	f.calls++
	f.lastInput = params
	if f.err != nil {
		return nil, f.err
	}
	return f.output, nil
}

func TestAssumeScopeRoleEagerlyRetrievesAndCachesCredentials(t *testing.T) {
	t.Parallel()

	client := &fakeAssumeRoleClient{
		output: &sts.AssumeRoleOutput{
			Credentials: &ststypes.Credentials{
				AccessKeyId:     awsv2.String("ASIATESTKEY123456"),
				SecretAccessKey: awsv2.String("test-secret-key"),
				SessionToken:    awsv2.String("test-session-token"),
				Expiration:      awsv2.Time(time.Now().Add(time.Hour).UTC()),
			},
		},
	}

	base := awsv2.Config{Region: "us-east-1"}
	assumed, err := assumeScopeRoleWithClient(
		context.Background(),
		base,
		client,
		"arn:aws:iam::123456789012:role/eshu-ecr-read",
		"external-id-secret-token",
	)
	if err != nil {
		t.Fatalf("assumeScopeRoleWithClient() error = %v", err)
	}
	if client.calls != 1 {
		t.Fatalf("STS AssumeRole calls = %d, want 1", client.calls)
	}
	if got := awsv2.ToString(client.lastInput.RoleArn); got != "arn:aws:iam::123456789012:role/eshu-ecr-read" {
		t.Fatalf("RoleArn = %q", got)
	}
	if got := awsv2.ToString(client.lastInput.ExternalId); got != "external-id-secret-token" {
		t.Fatalf("ExternalId = %q", got)
	}
	if got := awsv2.ToString(client.lastInput.RoleSessionName); got != "eshu-collector-oci-registry-read" {
		t.Fatalf("RoleSessionName = %q", got)
	}

	creds, err := assumed.Credentials.Retrieve(context.Background())
	if err != nil {
		t.Fatalf("cached Retrieve() error = %v", err)
	}
	if creds.AccessKeyID != "ASIATESTKEY123456" {
		t.Fatalf("AccessKeyID = %q", creds.AccessKeyID)
	}
	if client.calls != 1 {
		t.Fatalf("STS AssumeRole calls after cached Retrieve = %d, want 1", client.calls)
	}
}

func TestAssumeScopeRoleRejectsInvalidInputs(t *testing.T) {
	t.Parallel()

	client := &fakeAssumeRoleClient{}
	base := awsv2.Config{Region: "us-east-1"}

	if _, err := assumeScopeRoleWithClient(context.Background(), base, nil, "arn:aws:iam::123456789012:role/r", "ext"); err == nil {
		t.Fatal("nil client error = nil, want error")
	}
	if _, err := assumeScopeRoleWithClient(context.Background(), base, client, "  ", "ext"); err == nil {
		t.Fatal("blank roleARN error = nil, want error")
	}
	if _, err := assumeScopeRoleWithClient(context.Background(), base, client, "arn:aws:iam::123456789012:role/r", "  "); err == nil {
		t.Fatal("blank externalID error = nil, want error")
	}
}

func TestAssumeScopeRoleClassifiesFailuresSafely(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		err       error
		wantClass string
		wantText  string
	}{
		{
			name:      "access denied",
			err:       &smithy.GenericAPIError{Code: "AccessDenied", Message: "secret external-id-value denied", Fault: smithy.FaultClient},
			wantClass: regfail.RegistryFailureAuthDenied,
			wantText:  "AccessDenied",
		},
		{
			name:      "throttling",
			err:       &smithy.GenericAPIError{Code: "Throttling", Message: "slow down", Fault: smithy.FaultClient},
			wantClass: regfail.RegistryFailureRateLimited,
			wantText:  "Throttling",
		},
		{
			name:      "not found",
			err:       &smithy.GenericAPIError{Code: "RepositoryNotFoundException", Message: "missing", Fault: smithy.FaultClient},
			wantClass: regfail.RegistryFailureNotFound,
			wantText:  "RepositoryNotFoundException",
		},
		{
			name:      "service unavailable",
			err:       &smithy.GenericAPIError{Code: "ServiceUnavailable", Message: "try again", Fault: smithy.FaultServer},
			wantClass: regfail.RegistryFailureRetryable,
			wantText:  "ServiceUnavailable",
		},
		{
			name:      "unknown server fault",
			err:       &smithy.GenericAPIError{Code: "UnknownServerError", Message: "boom", Fault: smithy.FaultServer},
			wantClass: regfail.RegistryFailureRetryable,
			wantText:  "UnknownServerError",
		},
		{
			name:      "unknown client fault",
			err:       &smithy.GenericAPIError{Code: "MalformedPolicyDocument", Message: "secret details", Fault: smithy.FaultClient},
			wantClass: regfail.RegistryFailureTerminal,
			wantText:  "MalformedPolicyDocument",
		},
		{
			name:      "transient transport error",
			err:       io.ErrUnexpectedEOF,
			wantClass: regfail.RegistryFailureRetryable,
			wantText:  "aws sts assume_role request failed",
		},
		{
			name:      "opaque error redacts raw details",
			err:       errors.New("POST https://sts.us-east-1.amazonaws.com secret external-id-value"),
			wantClass: regfail.RegistryFailureTerminal,
			wantText:  "aws sts assume_role request failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := &fakeAssumeRoleClient{err: tc.err}
			_, err := assumeScopeRoleWithClient(
				context.Background(),
				awsv2.Config{Region: "us-east-1"},
				client,
				"arn:aws:iam::123456789012:role/eshu-ecr-read",
				"external-id-value",
			)
			if err == nil {
				t.Fatal("assumeScopeRoleWithClient() error = nil, want error")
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
			for _, leaked := range []string{"external-id-value", "https://sts.us-east-1.amazonaws.com", "secret"} {
				if strings.Contains(err.Error(), leaked) {
					t.Fatalf("error %q leaked %q", err.Error(), leaked)
				}
			}
		})
	}
}

func TestSafeAWSErrorPreservesContextAndNil(t *testing.T) {
	t.Parallel()

	if safeAWSError(context.Background(), "sts", "assume_role", nil) != nil {
		t.Fatal("safeAWSError(nil) != nil")
	}
	if !errors.Is(safeAWSError(context.Background(), "sts", "assume_role", context.Canceled), context.Canceled) {
		t.Fatal("safeAWSError did not preserve context.Canceled")
	}
	if !errors.Is(safeAWSError(context.Background(), "sts", "assume_role", context.DeadlineExceeded), context.DeadlineExceeded) {
		t.Fatal("safeAWSError did not preserve context.DeadlineExceeded")
	}
}

func TestPrivateRegistryAccountID(t *testing.T) {
	t.Parallel()

	cases := []struct {
		host string
		want string
		ok   bool
	}{
		{"123456789012.dkr.ecr.us-east-1.amazonaws.com", "123456789012", true},
		{"https://123456789012.dkr.ecr.us-gov-west-1.amazonaws.com/", "123456789012", true},
		{"123456789012.dkr.ecr-fips.us-east-1.amazonaws.com", "123456789012", true},
		{"123456789012.dkr.ecr.cn-north-1.amazonaws.com.cn", "123456789012", true},
		{"public.ecr.aws", "", false},
		{"12345.dkr.ecr.us-east-1.amazonaws.com", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := PrivateRegistryAccountID(tc.host)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("PrivateRegistryAccountID(%q) = (%q, %t), want (%q, %t)", tc.host, got, ok, tc.want, tc.ok)
		}
	}
}
