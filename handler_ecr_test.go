// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

func ecrDiscoveryClaim() sdk.Claim {
	claim := handlerClaim()
	claim.Scope.ID = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com"
	claim.GenerationID = "generation-ecr-discovery-1"
	return claim
}

func ecrDiscoveryConfig() map[string]any {
	return map[string]any{
		"provider":         "ecr",
		"registry_id":      "123456789012",
		"region":           "us-east-1",
		"scope_id":         "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com",
		"repository_limit": 500,
		"tag_limit":        10,
		"visibility":       "private",
		"auth_mode":        "credentialed",
		"source_uri":       "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
		"assume_role": map[string]any{
			"mode":        runtime.AssumeRoleModeCentral,
			"role_arn":    "arn:aws:iam::123456789012:role/eshu-ecr-read",
			"external_id": "external-id-1",
		},
	}
}

func TestHandleServesECRAccountWideDiscoveryCompleteAndPartial(t *testing.T) {
	t.Parallel()

	client := fullHandlerClient(t)
	run := func(truncated bool) sdk.Result {
		t.Helper()
		h := Handler{
			Now: func() time.Time { return parityObservedAt },
			NewClient: runtime.ClientFactoryFunc(func(context.Context, runtime.TargetConfig) (runtime.RegistryClient, error) {
				return client, nil
			}),
			Discoverer: runtime.RepositoryDiscovererFunc(func(context.Context, runtime.TargetConfig) (runtime.RepositoryDiscovery, error) {
				return runtime.RepositoryDiscovery{
					Repositories: []string{"team/api", "team/worker"},
					Truncated:    truncated,
					Client:       client,
				}, nil
			}),
		}
		res, err := h.Handle(context.Background(), Request{
			ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
			Claim:           ecrDiscoveryClaim(),
			Contract:        Contract(),
			Config:          ecrDiscoveryConfig(),
		})
		if err != nil {
			t.Fatalf("Handle() error = %v", err)
		}
		if _, err := sdk.NewValidator(Contract()).ValidateResult(res); err != nil {
			t.Fatalf("ValidateResult() error = %v", err)
		}
		return res
	}

	complete := run(false)
	if complete.State != sdk.ResultComplete {
		t.Fatalf("complete State = %q, want complete", complete.State)
	}
	if len(complete.Facts) == 0 {
		t.Fatal("complete result has no facts")
	}
	for _, fact := range complete.Facts {
		if fact.SourceRef.ScopeID != "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com" {
			t.Fatalf("fact %q SourceRef.ScopeID = %q", fact.Kind, fact.SourceRef.ScopeID)
		}
	}

	partial := run(true)
	if partial.State != sdk.ResultPartial {
		t.Fatalf("truncated State = %q, want partial", partial.State)
	}
	var foundWarningStatus bool
	for _, status := range partial.Statuses {
		if status.Class == sdk.StatusWarning && status.Partial && status.WarningCount > 0 {
			foundWarningStatus = true
		}
	}
	if !foundWarningStatus {
		t.Fatalf("partial Statuses = %+v, want warning status with Partial=true", partial.Statuses)
	}
	var foundTruncFact bool
	for _, fact := range partial.Facts {
		if fact.Kind == oci.FactKindWarning && fact.Payload["warning_code"] == oci.WarningRepositoryListTruncated {
			foundTruncFact = true
		}
	}
	if !foundTruncFact {
		t.Fatal("partial result missing repository_list_truncated warning fact")
	}
}

func TestHandleMapsDiscoveryAuthDenialToTerminalAuthDenied(t *testing.T) {
	t.Parallel()

	h := Handler{
		Now: func() time.Time { return parityObservedAt },
		NewClient: runtime.ClientFactoryFunc(func(context.Context, runtime.TargetConfig) (runtime.RegistryClient, error) {
			return fullHandlerClient(t), nil
		}),
		Discoverer: runtime.RepositoryDiscovererFunc(func(context.Context, runtime.TargetConfig) (runtime.RepositoryDiscovery, error) {
			return runtime.RepositoryDiscovery{}, regfail.RegistryFailure{
				Class:   regfail.RegistryFailureAuthDenied,
				Message: "aws sts api error code=AccessDenied fault=client",
				Details: "provider=ecr operation=assume_role",
			}
		}),
	}
	res, err := h.Handle(context.Background(), Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           ecrDiscoveryClaim(),
		Contract:        Contract(),
		Config:          ecrDiscoveryConfig(),
	})
	if err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	if res.State != sdk.ResultTerminal || res.Statuses[0].FailureClass != regfail.RegistryFailureAuthDenied {
		t.Fatalf("result = state:%q statuses:%+v, want terminal auth_denied", res.State, res.Statuses)
	}
}
