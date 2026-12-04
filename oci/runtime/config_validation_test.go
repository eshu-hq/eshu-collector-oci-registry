// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"strings"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
)

func TestTargetConfigDiscoveryAndAssumeRoleValidation(t *testing.T) {
	t.Parallel()

	t.Run("valid ecr discovery target derives registry_id and scope", func(t *testing.T) {
		t.Parallel()
		got, err := (TargetConfig{
			Provider:        oci.ProviderECR,
			Registry:        "123456789012.dkr.ecr.us-east-1.amazonaws.com",
			Region:          "us-east-1",
			ScopeIDOverride: "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com",
			AssumeRole: &AssumeRoleConfig{
				Mode:       AssumeRoleModeCentral,
				RoleARN:    "arn:aws:iam::123456789012:role/eshu/ecr-read",
				ExternalID: "ext-123",
			},
		}).Validate()
		if err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
		if !got.IsDiscoveryTarget() || !got.DiscoverRepositories {
			t.Fatal("expected discovery target")
		}
		if got.RegistryID != "123456789012" {
			t.Fatalf("RegistryID = %q, want 123456789012", got.RegistryID)
		}
		if got.RepositoryLimit != defaultRepositoryLimit {
			t.Fatalf("RepositoryLimit = %d, want %d", got.RepositoryLimit, defaultRepositoryLimit)
		}
		scopeID, err := got.ScopeID()
		if err != nil || scopeID != "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com" {
			t.Fatalf("ScopeID() = (%q, %v)", scopeID, err)
		}
	})

	t.Run("valid govcloud assume role on single repo ecr target", func(t *testing.T) {
		t.Parallel()
		got, err := (TargetConfig{
			Provider:        oci.ProviderECR,
			Registry:        "123456789012.dkr.ecr.us-gov-west-1.amazonaws.com",
			Repository:      "team/api",
			Region:          "us-gov-west-1",
			RegistryID:      "123456789012",
			RepositoryLimit: 2000,
			AssumeRole: &AssumeRoleConfig{
				Mode:       AssumeRoleModeCentral,
				RoleARN:    "arn:aws-us-gov:iam::123456789012:role/ecr-reader",
				ExternalID: "ext-gov",
			},
		}).Validate()
		if err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
		if got.IsDiscoveryTarget() {
			t.Fatal("single-repo target reported IsDiscoveryTarget() = true")
		}
		if got.RepositoryLimit != 2000 {
			t.Fatalf("RepositoryLimit = %d, want 2000", got.RepositoryLimit)
		}
	})

	t.Run("valid ecr target normalizes matching region to lowercase", func(t *testing.T) {
		t.Parallel()
		got, err := (TargetConfig{
			Provider:   oci.ProviderECR,
			Registry:   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
			Repository: "team/api",
			Region:     "US-EAST-1",
		}).Validate()
		if err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
		if got.Region != "us-east-1" {
			t.Fatalf("Region = %q, want us-east-1", got.Region)
		}
	})

	cases := []struct {
		name    string
		target  TargetConfig
		wantErr string
	}{
		{
			name: "scope_id mismatch fails closed",
			target: TargetConfig{
				Provider:        oci.ProviderECR,
				Registry:        "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				Region:          "us-east-1",
				ScopeIDOverride: "oci-registry://999999999999.dkr.ecr.us-east-1.amazonaws.com",
			},
			wantErr: "does not match canonical target scope",
		},
		{
			name: "discovery requires region",
			target: TargetConfig{
				Provider: oci.ProviderECR,
				Registry: "123456789012.dkr.ecr.us-east-1.amazonaws.com",
			},
			wantErr: "region is required",
		},
		{
			name: "discovery rejects public ecr host",
			target: TargetConfig{
				Provider: oci.ProviderECR,
				Registry: "public.ecr.aws",
				Region:   "us-east-1",
			},
			wantErr: "private ECR registry host",
		},
		{
			name: "discovery rejects mismatched registry_id",
			target: TargetConfig{
				Provider:   oci.ProviderECR,
				Registry:   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				RegistryID: "999999999999",
				Region:     "us-east-1",
			},
			wantErr: "registry_id does not match",
		},
		{
			name: "single-repo ecr rejects mismatched registry_id",
			target: TargetConfig{
				Provider:   oci.ProviderECR,
				Registry:   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				RegistryID: "999999999999",
				Repository: "team/api",
				Region:     "us-east-1",
			},
			wantErr: "registry_id does not match ecr registry host account",
		},
		{
			name: "single-repo ecr rejects mismatched registry_id without region",
			target: TargetConfig{
				Provider:   oci.ProviderECR,
				Registry:   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				RegistryID: "999999999999",
				Repository: "team/api",
			},
			wantErr: "registry_id does not match ecr registry host account",
		},
		{
			name: "discovery rejects mismatched region",
			target: TargetConfig{
				Provider: oci.ProviderECR,
				Registry: "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				Region:   "us-west-2",
			},
			wantErr: "does not match ecr registry host region",
		},
		{
			name: "single-repo ecr rejects mismatched region",
			target: TargetConfig{
				Provider:   oci.ProviderECR,
				Registry:   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				Repository: "team/api",
				Region:     "eu-west-1",
			},
			wantErr: "does not match ecr registry host region",
		},
		{
			name: "discovery rejects references",
			target: TargetConfig{
				Provider:   oci.ProviderECR,
				Registry:   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				Region:     "us-east-1",
				References: []string{"latest"},
			},
			wantErr: "references cannot be configured",
		},
		{
			name: "discovery rejects unsupported provider",
			target: TargetConfig{
				Provider:             oci.ProviderDockerHub,
				Registry:             "registry-1.docker.io",
				DiscoverRepositories: true,
			},
			wantErr: "only supported for ecr and ghcr",
		},
		{
			name: "discovery rejects non-blank repository when forced",
			target: TargetConfig{
				Provider:             oci.ProviderECR,
				Registry:             "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				Region:               "us-east-1",
				Repository:           "team/api",
				DiscoverRepositories: true,
			},
			wantErr: "repository must be blank",
		},
		{
			name: "repository_limit negative rejected",
			target: TargetConfig{
				Provider:        oci.ProviderECR,
				Registry:        "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				Region:          "us-east-1",
				RepositoryLimit: -1,
			},
			wantErr: "repository_limit must be between 0 and 2000",
		},
		{
			name: "repository_limit above max rejected",
			target: TargetConfig{
				Provider:        oci.ProviderECR,
				Registry:        "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				Region:          "us-east-1",
				RepositoryLimit: 2001,
			},
			wantErr: "repository_limit must be between 0 and 2000",
		},
		{
			name: "assume_role rejected on non-ecr",
			target: TargetConfig{
				Provider:   oci.ProviderDockerHub,
				Registry:   "registry-1.docker.io",
				Repository: "library/busybox",
				AssumeRole: &AssumeRoleConfig{
					Mode:       AssumeRoleModeCentral,
					RoleARN:    "arn:aws:iam::123456789012:role/r",
					ExternalID: "ext",
				},
			},
			wantErr: "assume_role is only supported for ecr",
		},
		{
			name: "assume_role rejects wrong mode",
			target: TargetConfig{
				Provider: oci.ProviderECR,
				Registry: "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				Region:   "us-east-1",
				AssumeRole: &AssumeRoleConfig{
					Mode:       "direct",
					RoleARN:    "arn:aws:iam::123456789012:role/r",
					ExternalID: "ext",
				},
			},
			wantErr: "assume_role.mode must be",
		},
		{
			name: "assume_role rejects bad arn",
			target: TargetConfig{
				Provider: oci.ProviderECR,
				Registry: "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				Region:   "us-east-1",
				AssumeRole: &AssumeRoleConfig{
					Mode:       AssumeRoleModeCentral,
					RoleARN:    "arn:aws-cn:iam::123456789012:role/r",
					ExternalID: "ext",
				},
			},
			wantErr: "assume_role.role_arn must be a valid AWS IAM role ARN",
		},
		{
			name: "assume_role rejects blank external_id",
			target: TargetConfig{
				Provider: oci.ProviderECR,
				Registry: "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				Region:   "us-east-1",
				AssumeRole: &AssumeRoleConfig{
					Mode:       AssumeRoleModeCentral,
					RoleARN:    "arn:aws:iam::123456789012:role/r",
					ExternalID: "   ",
				},
			},
			wantErr: "assume_role.external_id is required",
		},
		{
			name: "assume_role rejects account mismatch",
			target: TargetConfig{
				Provider: oci.ProviderECR,
				Registry: "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				Region:   "us-east-1",
				AssumeRole: &AssumeRoleConfig{
					Mode:       AssumeRoleModeCentral,
					RoleARN:    "arn:aws:iam::999999999999:role/r",
					ExternalID: "ext",
				},
			},
			wantErr: "does not match target ECR account",
		},
		{
			name: "assume_role rejects public ecr without registry_id",
			target: TargetConfig{
				Provider:   oci.ProviderECR,
				Registry:   "public.ecr.aws",
				Repository: "org/app",
				AssumeRole: &AssumeRoleConfig{
					Mode:       AssumeRoleModeCentral,
					RoleARN:    "arn:aws:iam::123456789012:role/r",
					ExternalID: "ext",
				},
			},
			wantErr: "assume_role requires registry_id or a private ECR registry host",
		},
		{
			name: "assume_role rejects registry_id mismatching host on single repo",
			target: TargetConfig{
				Provider:   oci.ProviderECR,
				Registry:   "123456789012.dkr.ecr.us-east-1.amazonaws.com",
				RegistryID: "999999999999",
				Repository: "team/api",
				AssumeRole: &AssumeRoleConfig{
					Mode:       AssumeRoleModeCentral,
					RoleARN:    "arn:aws:iam::999999999999:role/r",
					ExternalID: "ext",
				},
			},
			wantErr: "registry_id does not match ecr registry host account",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := tc.target.Validate()
			if err == nil {
				t.Fatalf("Validate() error = nil, want substring %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}

	if _, err := (TargetConfig{Provider: oci.ProviderECR}).ScopeID(); err == nil {
		t.Fatal("ScopeID() on blank-registry ECR discovery target = nil, want error")
	}
}
