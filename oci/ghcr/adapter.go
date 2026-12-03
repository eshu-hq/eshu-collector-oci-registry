// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ghcr

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

const (
	// RegistryHost is the canonical GitHub Container Registry host.
	RegistryHost = "ghcr.io"
	// DistributionBaseURL is GHCR's Distribution API endpoint.
	DistributionBaseURL   = "https://ghcr.io"
	tokenRealm            = "https://ghcr.io/token" // #nosec G101 -- URL of the GHCR token endpoint, not a credential value
	tokenService          = "ghcr.io"
	tokenExchangeUsername = "x-access-token"
)

// Config describes GHCR repository access.
type Config struct {
	Repository  string
	Username    string
	Password    string
	BearerToken string
	Client      *http.Client
}

// OrgName normalizes and validates a GitHub organization name for GHCR API
// requests and scope identities.
func OrgName(org string) (string, error) {
	org = strings.ToLower(strings.TrimSpace(org))
	if org == "" {
		return "", fmt.Errorf("ghcr org is required")
	}
	if strings.ContainsAny(org, "/\\") {
		return "", fmt.Errorf("ghcr org must not contain slashes")
	}
	if strings.ContainsFunc(org, unicode.IsSpace) {
		return "", fmt.Errorf("ghcr org must not contain whitespace")
	}
	if !isValidPathSegment(org) {
		return "", fmt.Errorf("ghcr org must be a valid path segment")
	}
	return org, nil
}

// OrgScopeID returns the canonical Eshu scope identifier for a GHCR
// organization.
func OrgScopeID(org string) (string, error) {
	normalized, err := OrgName(org)
	if err != nil {
		return "", err
	}
	return "oci-registry://" + RegistryHost + "/" + normalized, nil
}

func isValidPathSegment(segment string) bool {
	if segment == "" || segment == "." || segment == ".." {
		return false
	}
	for _, r := range segment {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// RepositoryName normalizes GHCR owner/image repository names.
func RepositoryName(repository string) (string, error) {
	repository = strings.ToLower(strings.Trim(strings.TrimSpace(repository), "/"))
	if repository == "" {
		return "", fmt.Errorf("ghcr repository is required")
	}
	if strings.Contains(repository, "//") {
		return "", fmt.Errorf("ghcr repository must not contain empty path segments")
	}
	if !strings.Contains(repository, "/") {
		return "", fmt.Errorf("ghcr repository must include owner and image name")
	}
	return repository, nil
}

// RepositoryIdentity builds the shared OCI identity for a GHCR repository.
func RepositoryIdentity(repository string) (oci.RepositoryIdentity, error) {
	repository, err := RepositoryName(repository)
	if err != nil {
		return oci.RepositoryIdentity{}, err
	}
	return oci.RepositoryIdentity{
		Provider:   oci.ProviderGHCR,
		Registry:   RegistryHost,
		Repository: repository,
	}, nil
}

// NewDistributionClient creates a GHCR Distribution client with a pull token
// for one repository.
func NewDistributionClient(ctx context.Context, config Config) (*distribution.Client, error) {
	repository, err := RepositoryName(config.Repository)
	if err != nil {
		return nil, err
	}
	username := strings.TrimSpace(config.Username)
	password := config.Password
	if bearer := strings.TrimSpace(config.BearerToken); bearer != "" && username == "" && strings.TrimSpace(password) == "" {
		username = tokenExchangeUsername
		password = bearer
	} else if username == "" && strings.TrimSpace(password) != "" {
		username = tokenExchangeUsername
	}
	token, err := distribution.FetchBearerToken(ctx, distribution.TokenConfig{
		Realm:    tokenRealm,
		Service:  tokenService,
		Scope:    "repository:" + repository + ":pull",
		Username: username,
		Password: password,
		Client:   config.Client,
	})
	if err != nil {
		return nil, err
	}
	return distribution.NewClient(distribution.ClientConfig{
		BaseURL:     DistributionBaseURL,
		BearerToken: token,
		Client:      config.Client,
	})
}
