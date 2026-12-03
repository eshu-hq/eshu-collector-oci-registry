// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"errors"
	"fmt"
	"strings"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
)

const assumeRoleSessionName = "eshu-collector-oci-registry-read"

// AssumeScopeRole assumes a cross-account IAM role with an ExternalID and
// eagerly retrieves credentials once into a credentials cache so STS denial
// fails immediately without leaking credential values and downstream ECR calls
// reuse the cached temporary credentials.
func AssumeScopeRole(
	ctx context.Context,
	base awsv2.Config,
	roleARN string,
	externalID string,
) (awsv2.Config, error) {
	return assumeScopeRoleWithClient(ctx, base, sts.NewFromConfig(base), roleARN, externalID)
}

func assumeScopeRoleWithClient(
	ctx context.Context,
	base awsv2.Config,
	client stscreds.AssumeRoleAPIClient,
	roleARN string,
	externalID string,
) (awsv2.Config, error) {
	if client == nil {
		return awsv2.Config{}, fmt.Errorf("assume ecr role: sts client is required")
	}
	roleARN = strings.TrimSpace(roleARN)
	if roleARN == "" {
		return awsv2.Config{}, fmt.Errorf("assume ecr role: role_arn is required")
	}
	externalID = strings.TrimSpace(externalID)
	if externalID == "" {
		return awsv2.Config{}, fmt.Errorf("assume ecr role: external_id is required")
	}

	provider := stscreds.NewAssumeRoleProvider(client, roleARN, func(o *stscreds.AssumeRoleOptions) {
		o.ExternalID = awsv2.String(externalID)
		o.RoleSessionName = assumeRoleSessionName
	})
	cached := awsv2.NewCredentialsCache(provider)
	if _, err := cached.Retrieve(ctx); err != nil {
		return awsv2.Config{}, fmt.Errorf("assume ecr role: %w", safeAWSError(ctx, "sts", "assume_role", err))
	}

	assumed := base.Copy()
	assumed.Credentials = cached
	return assumed, nil
}

func safeAWSError(ctx context.Context, service, operation string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	details := fmt.Sprintf("provider=ecr operation=%s", operation)
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := strings.TrimSpace(apiErr.ErrorCode())
		fault := apiErr.ErrorFault()
		return regfail.RegistryFailure{
			Class:   awsAPIFailureClass(code, fault),
			Message: fmt.Sprintf("aws %s api error code=%s fault=%s", service, code, fault),
			Details: details,
		}
	}
	class := regfail.RegistryFailureTerminal
	if httpx.IsTransientTransportError(ctx, err) {
		class = regfail.RegistryFailureRetryable
	}
	return regfail.RegistryFailure{
		Class:   class,
		Message: fmt.Sprintf("aws %s %s request failed", service, operation),
		Details: details,
	}
}

func awsAPIFailureClass(code string, fault smithy.ErrorFault) string {
	switch code {
	case "AccessDenied",
		"AccessDeniedException",
		"ExpiredToken",
		"ExpiredTokenException",
		"IncompleteSignature",
		"InvalidClientTokenId",
		"InvalidIdentityToken",
		"RegionDisabledException",
		"SignatureDoesNotMatch",
		"UnrecognizedClientException":
		return regfail.RegistryFailureAuthDenied
	case "LimitExceededException",
		"RequestLimitExceeded",
		"Throttling",
		"ThrottlingException",
		"TooManyRequestsException":
		return regfail.RegistryFailureRateLimited
	case "RegistryNotFoundException",
		"RepositoryNotFoundException":
		return regfail.RegistryFailureNotFound
	case "InternalFailure",
		"RequestTimeout",
		"RequestTimeoutException",
		"ServiceUnavailable":
		return regfail.RegistryFailureRetryable
	}
	if fault == smithy.FaultServer {
		return regfail.RegistryFailureRetryable
	}
	return regfail.RegistryFailureTerminal
}
