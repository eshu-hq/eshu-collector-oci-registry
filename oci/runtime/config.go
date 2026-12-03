// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
)

const (
	defaultTagLimit        = 20
	maxTagLimit            = 100
	defaultRepositoryLimit = 500
	maxRepositoryLimit     = 2000
	defaultPollInterval    = 5 * time.Minute

	// AssumeRoleModeCentral is the supported cross-account AWS STS role
	// assumption mode.
	AssumeRoleModeCentral = "central_assume_role"
)

var (
	ecrAssumeRoleARNPattern       = regexp.MustCompile(`^arn:(aws|aws-us-gov):iam::([0-9]{12}):role/(\S+)$`)
	ecrPrivateRegistryHostPattern = regexp.MustCompile(`^([0-9]{12})\.dkr\.ecr(?:-fips)?\.([a-z0-9-]+)\.amazonaws\.com(?:\.cn)?$`)
)

// AssumeRoleConfig configures cross-account AWS STS role assumption for an ECR
// target.
type AssumeRoleConfig struct {
	Mode       string
	RoleARN    string
	ExternalID string
}

// Config describes one OCI registry collector runtime.
type Config struct {
	CollectorInstanceID string
	PollInterval        time.Duration
	Targets             []TargetConfig
	// AllowEmptySuccessor is the explicit operator attestation that an
	// empty or sharply shrunken successor generation is legitimate for
	// every target of this collector instance (for example an emptied
	// estate). The source stamps it onto the generation as
	// TrustedDeletion, which bypasses the ingestion store's
	// successor-emptiness backstop. It defaults to false: without it the
	// store refuses to replace a content-bearing active generation with
	// an empty or sharply shrunken one. Prefer the per-target key when
	// only some repositories may legitimately empty.
	AllowEmptySuccessor bool
}

// TargetConfig describes one bounded OCI registry scan target: either a single
// repository or a registry-wide discovery target (for example account-wide ECR
// discovery when Repository is blank).
type TargetConfig struct {
	Provider             oci.Provider
	Registry             string
	BaseURL              string
	RepositoryKey        string
	Repository           string
	Region               string
	RegistryID           string
	RegistryHost         string
	ScopeIDOverride      string
	AssumeRole           *AssumeRoleConfig
	References           []string
	TagLimit             int
	RepositoryLimit      int
	DiscoverRepositories bool
	Visibility           oci.Visibility
	AuthMode             oci.AuthMode
	SourceURI            string
	Username             string
	Password             string
	BearerToken          string
	AWSProfile           string
	FencingToken         int64
	TLS                  TLSConfig
	// AllowEmptySuccessor is the explicit operator attestation that an
	// empty or sharply shrunken successor generation is legitimate for
	// this repository (for example after all tags were deleted). The
	// source stamps it onto the generation as TrustedDeletion, which
	// bypasses the ingestion store's successor-emptiness backstop. It
	// defaults to false: without it the store refuses to replace a
	// content-bearing active generation with an empty or sharply
	// shrunken one.
	AllowEmptySuccessor bool
}

// IsDiscoveryTarget reports whether this target enumerates repositories across
// a registry/account scope instead of scanning one explicit repository.
func (t TargetConfig) IsDiscoveryTarget() bool {
	if t.DiscoverRepositories {
		return true
	}
	return oci.Provider(strings.TrimSpace(string(t.Provider))) == oci.ProviderECR &&
		strings.Trim(strings.TrimSpace(t.Repository), "/") == ""
}

// Validate normalizes and validates one target configuration.
func (t TargetConfig) Validate() (TargetConfig, error) {
	return t.validated()
}

func (c Config) validated() (Config, error) {
	collectorID := strings.TrimSpace(c.CollectorInstanceID)
	if collectorID == "" {
		return Config{}, fmt.Errorf("collector instance ID is required")
	}
	pollInterval := c.PollInterval
	if pollInterval == 0 {
		pollInterval = defaultPollInterval
	}
	if pollInterval < 0 {
		return Config{}, fmt.Errorf("poll interval must not be negative")
	}
	if len(c.Targets) == 0 {
		return Config{}, fmt.Errorf("at least one OCI registry target is required")
	}
	targets := make([]TargetConfig, 0, len(c.Targets))
	for i, target := range c.Targets {
		validated, err := target.validated()
		if err != nil {
			return Config{}, fmt.Errorf("target %d: %w", i, err)
		}
		targets = append(targets, validated)
	}
	return Config{CollectorInstanceID: collectorID, PollInterval: pollInterval, Targets: targets, AllowEmptySuccessor: c.AllowEmptySuccessor}, nil
}

func (t TargetConfig) validated() (TargetConfig, error) {
	provider := oci.Provider(strings.TrimSpace(string(t.Provider)))
	if provider == "" {
		return TargetConfig{}, fmt.Errorf("provider is required")
	}
	registry := strings.TrimSpace(t.Registry)
	if registry == "" {
		return TargetConfig{}, fmt.Errorf("registry is required")
	}
	repository := strings.Trim(strings.TrimSpace(t.Repository), "/")
	region := strings.TrimSpace(t.Region)
	registryID := strings.TrimSpace(t.RegistryID)
	discover := t.DiscoverRepositories || (provider == oci.ProviderECR && repository == "")

	hostAccount, hostRegion, hasPrivateECRHost := ecrPrivateHostParts(registry)
	if provider == oci.ProviderECR && hasPrivateECRHost && region != "" && hostRegion != strings.ToLower(region) {
		return TargetConfig{}, fmt.Errorf("region %q does not match ecr registry host region %q", region, hostRegion)
	}

	if discover {
		if provider != oci.ProviderECR {
			return TargetConfig{}, fmt.Errorf("multi-repository discovery is only supported for ecr targets")
		}
		if repository != "" {
			return TargetConfig{}, fmt.Errorf("repository must be blank for multi-repository discovery targets")
		}
		if region == "" {
			return TargetConfig{}, fmt.Errorf("region is required for ecr repository discovery")
		}
		if !hasPrivateECRHost {
			return TargetConfig{}, fmt.Errorf("ecr repository discovery requires a private ECR registry host")
		}
		if registryID != "" && registryID != hostAccount {
			return TargetConfig{}, fmt.Errorf("registry_id does not match ecr registry host account")
		}
		if registryID == "" {
			registryID = hostAccount
		}
	} else if repository == "" {
		return TargetConfig{}, fmt.Errorf("repository is required")
	}

	tagLimit := t.TagLimit
	if tagLimit == 0 {
		tagLimit = defaultTagLimit
	}
	if tagLimit < 0 || tagLimit > maxTagLimit {
		return TargetConfig{}, fmt.Errorf("tag_limit must be between 0 and %d", maxTagLimit)
	}

	repositoryLimit := t.RepositoryLimit
	if repositoryLimit == 0 {
		repositoryLimit = defaultRepositoryLimit
	}
	if repositoryLimit < 0 || repositoryLimit > maxRepositoryLimit {
		return TargetConfig{}, fmt.Errorf("repository_limit must be between 0 and %d", maxRepositoryLimit)
	}

	references := make([]string, 0, len(t.References))
	for _, ref := range t.References {
		ref = strings.TrimSpace(ref)
		if ref != "" {
			references = append(references, ref)
		}
	}
	if discover && len(references) > 0 {
		return TargetConfig{}, fmt.Errorf("references cannot be configured for multi-repository discovery targets")
	}

	var assumeRole *AssumeRoleConfig
	if t.AssumeRole != nil {
		validatedRole, err := validateAssumeRole(provider, registry, registryID, *t.AssumeRole)
		if err != nil {
			return TargetConfig{}, err
		}
		assumeRole = validatedRole
	}

	validated := TargetConfig{
		Provider:             provider,
		Registry:             registry,
		BaseURL:              strings.TrimSpace(t.BaseURL),
		RepositoryKey:        strings.TrimSpace(t.RepositoryKey),
		Repository:           repository,
		Region:               region,
		RegistryID:           registryID,
		RegistryHost:         strings.TrimSpace(t.RegistryHost),
		ScopeIDOverride:      strings.TrimSpace(t.ScopeIDOverride),
		AssumeRole:           assumeRole,
		References:           references,
		TagLimit:             tagLimit,
		RepositoryLimit:      repositoryLimit,
		DiscoverRepositories: discover,
		Visibility:           t.Visibility,
		AuthMode:             t.AuthMode,
		SourceURI:            strings.TrimSpace(t.SourceURI),
		Username:             strings.TrimSpace(t.Username),
		Password:             t.Password,
		BearerToken:          strings.TrimSpace(t.BearerToken),
		AWSProfile:           strings.TrimSpace(t.AWSProfile),
		FencingToken:         t.FencingToken,
		TLS:                  t.TLS,
		// Only an explicitly attested repository bypasses the ingestion
		// store's successor-emptiness backstop.
		AllowEmptySuccessor: t.AllowEmptySuccessor,
	}
	if validated.ScopeIDOverride != "" {
		canonical, err := validated.ScopeID()
		if err != nil {
			return TargetConfig{}, err
		}
		if validated.ScopeIDOverride != canonical {
			return TargetConfig{}, fmt.Errorf("scope_id %q does not match canonical target scope %q", validated.ScopeIDOverride, canonical)
		}
	}
	return validated, nil
}

func validateAssumeRole(provider oci.Provider, registry, registryID string, cfg AssumeRoleConfig) (*AssumeRoleConfig, error) {
	if provider != oci.ProviderECR {
		return nil, fmt.Errorf("assume_role is only supported for ecr targets")
	}
	mode := strings.TrimSpace(cfg.Mode)
	if mode != AssumeRoleModeCentral {
		return nil, fmt.Errorf("assume_role.mode must be %q", AssumeRoleModeCentral)
	}
	roleARN := strings.TrimSpace(cfg.RoleARN)
	matches := ecrAssumeRoleARNPattern.FindStringSubmatch(roleARN)
	if len(matches) < 4 {
		return nil, fmt.Errorf("assume_role.role_arn must be a valid AWS IAM role ARN")
	}
	roleAccount := matches[2]
	externalID := strings.TrimSpace(cfg.ExternalID)
	if externalID == "" {
		return nil, fmt.Errorf("assume_role.external_id is required")
	}

	hostAccount, _, hasHostAccount := ecrPrivateHostParts(registry)
	if registryID != "" && hasHostAccount && registryID != hostAccount {
		return nil, fmt.Errorf("registry_id does not match ecr registry host account")
	}
	targetAccount := registryID
	if targetAccount == "" {
		targetAccount = hostAccount
	}
	if targetAccount == "" {
		return nil, fmt.Errorf("assume_role requires registry_id or a private ECR registry host")
	}
	if roleAccount != targetAccount {
		return nil, fmt.Errorf("assume_role.role_arn account does not match target ECR account")
	}
	return &AssumeRoleConfig{
		Mode:       mode,
		RoleARN:    roleARN,
		ExternalID: externalID,
	}, nil
}

func ecrPrivateHostParts(registryHost string) (accountID, region string, ok bool) {
	host := oci.NormalizeRegistry(registryHost)
	matches := ecrPrivateRegistryHostPattern.FindStringSubmatch(host)
	if len(matches) < 3 {
		return "", "", false
	}
	return matches[1], matches[2], true
}

func (t TargetConfig) identity() oci.RepositoryIdentity {
	return oci.RepositoryIdentity{
		Provider:   t.Provider,
		Registry:   t.Registry,
		Repository: t.Repository,
	}
}

// ScopeID returns the stable scope ID for the target: the normalized
// repository identity for single-repository targets or the normalized registry
// scope (oci-registry://<registry>) for account-wide discovery targets.
func (t TargetConfig) ScopeID() (string, error) {
	if t.IsDiscoveryTarget() {
		registry := oci.NormalizeRegistry(t.Registry)
		if registry == "" {
			return "", fmt.Errorf("oci repository registry must not be blank")
		}
		return "oci-registry://" + registry, nil
	}
	identity, err := oci.NormalizeRepositoryIdentity(t.identity())
	if err != nil {
		return "", err
	}
	return identity.ScopeID, nil
}
