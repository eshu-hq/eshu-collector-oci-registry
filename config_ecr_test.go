// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"strings"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
)

func TestResolveTargetECRAccountWideDiscoveryAndAssumeRole(t *testing.T) {
	t.Parallel()

	const wantScope = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com"
	config := map[string]any{
		"provider":         "ecr",
		"registry_id":      "123456789012",
		"region":           "us-east-1",
		"scope_id":         wantScope,
		"repository_limit": 750,
		"source_uri":       "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
		"assume_role": map[string]any{
			"mode":        runtime.AssumeRoleModeCentral,
			"role_arn":    "arn:aws:iam::123456789012:role/eshu-ecr-read",
			"external_id": "secret-external-id-value",
		},
	}

	target, _, err := resolveTarget(config, wantScope, blankGetenv)
	if err != nil {
		t.Fatalf("resolveTarget() error = %v", err)
	}
	if !target.IsDiscoveryTarget() {
		t.Fatal("IsDiscoveryTarget() = false, want true")
	}
	if target.RepositoryLimit != 750 {
		t.Fatalf("RepositoryLimit = %d, want 750", target.RepositoryLimit)
	}
	if target.AssumeRole == nil || target.AssumeRole.ExternalID != "secret-external-id-value" {
		t.Fatalf("AssumeRole = %+v", target.AssumeRole)
	}
	if scope, err := target.ScopeID(); err != nil || scope != wantScope {
		t.Fatalf("ScopeID() = (%q, %v), want %q", scope, err, wantScope)
	}
}

func TestResolveTargetECRDiscoveryExplicitPrivateHostWithoutRegistryID(t *testing.T) {
	t.Parallel()

	const wantScope = "oci-registry://123456789012.dkr.ecr.us-gov-west-1.amazonaws.com"
	config := map[string]any{
		"provider":   "ecr",
		"registry":   "123456789012.dkr.ecr.us-gov-west-1.amazonaws.com",
		"region":     "us-gov-west-1",
		"source_uri": "https://123456789012.dkr.ecr.us-gov-west-1.amazonaws.com",
		"assume_role": map[string]any{
			"mode":        runtime.AssumeRoleModeCentral,
			"role_arn":    "arn:aws-us-gov:iam::123456789012:role/eshu-ecr-read",
			"external_id": "gov-external-id",
		},
	}

	target, _, err := resolveTarget(config, wantScope, blankGetenv)
	if err != nil {
		t.Fatalf("resolveTarget() error = %v", err)
	}
	if target.RegistryID != "123456789012" {
		t.Fatalf("RegistryID = %q, want 123456789012", target.RegistryID)
	}
	if target.RepositoryLimit != 500 {
		t.Fatalf("RepositoryLimit = %d, want default 500", target.RepositoryLimit)
	}
}

func TestResolveTargetRejectsInvalidECRDiscoveryAndAssumeRoleConfigs(t *testing.T) {
	t.Parallel()

	const scope = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com"
	cases := []struct {
		name    string
		config  map[string]any
		scopeID string
		wantErr string
		noEcho  string
	}{
		{
			name: "unknown field inside assume_role fails closed without echoing key",
			config: map[string]any{
				"provider":    "ecr",
				"registry_id": "123456789012",
				"region":      "us-east-1",
				"source_uri":  "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
				"assume_role": map[string]any{
					"mode":        "central_assume_role",
					"role_arn":    "arn:aws:iam::123456789012:role/r",
					"external_id": "ext-123",
					"secret_key":  "SHOULD_NOT_ECHO",
				},
			},
			scopeID: scope,
			wantErr: "unknown field",
			noEcho:  "secret_key",
		},
		{
			name: "assume_role rejected on dockerhub",
			config: map[string]any{
				"provider":   "dockerhub",
				"repository": "library/busybox",
				"source_uri": "https://registry-1.docker.io/v2/library/busybox",
				"assume_role": map[string]any{
					"mode":        "central_assume_role",
					"role_arn":    "arn:aws:iam::123456789012:role/r",
					"external_id": "secret-ext-1",
				},
			},
			scopeID: "oci-registry://docker.io/library/busybox",
			wantErr: "assume_role is only supported for ecr",
			noEcho:  "secret-ext-1",
		},
		{
			name: "assume_role account mismatch rejected without echoing external_id",
			config: map[string]any{
				"provider":    "ecr",
				"registry_id": "123456789012",
				"region":      "us-east-1",
				"source_uri":  "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
				"assume_role": map[string]any{
					"mode":        "central_assume_role",
					"role_arn":    "arn:aws:iam::999999999999:role/r",
					"external_id": "secret-ext-2",
				},
			},
			scopeID: scope,
			wantErr: "does not match target ECR account",
			noEcho:  "secret-ext-2",
		},
		{
			name: "references rejected in discovery mode",
			config: map[string]any{
				"provider":    "ecr",
				"registry_id": "123456789012",
				"region":      "us-east-1",
				"references":  []string{"latest"},
				"source_uri":  "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
			},
			scopeID: scope,
			wantErr: "references cannot be configured",
		},
		{
			name: "repository_limit above 2000 rejected",
			config: map[string]any{
				"provider":         "ecr",
				"registry_id":      "123456789012",
				"region":           "us-east-1",
				"repository_limit": 2001,
				"source_uri":       "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
			},
			scopeID: scope,
			wantErr: "repository_limit must be between 0 and 2000",
		},
		{
			name: "single-repo private ecr rejects mismatched registry_id",
			config: map[string]any{
				"provider":    "ecr",
				"registry":    "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				"registry_id": "999999999999",
				"repository":  "team/api",
				"region":      "us-east-1",
				"source_uri":  "https://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api",
			},
			scopeID: "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com/team/api",
			wantErr: "registry_id does not match ecr registry host account",
		},
		{
			name: "explicit scope_id mismatch fails closed",
			config: map[string]any{
				"provider":    "ecr",
				"registry_id": "123456789012",
				"region":      "us-east-1",
				"scope_id":    "oci-registry://123456789012.dkr.ecr.us-west-2.amazonaws.com",
				"source_uri":  "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
			},
			scopeID: scope,
			wantErr: "does not match canonical target scope",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := resolveTarget(tc.config, tc.scopeID, blankGetenv)
			if err == nil {
				t.Fatalf("resolveTarget() error = nil, want substring %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("resolveTarget() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
			if tc.noEcho != "" && strings.Contains(err.Error(), tc.noEcho) {
				t.Fatalf("resolveTarget() error = %q echoed %q", err.Error(), tc.noEcho)
			}
		})
	}
}
