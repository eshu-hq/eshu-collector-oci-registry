// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awsecr "github.com/aws/aws-sdk-go-v2/service/ecr"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/acr"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/dockerhub"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/ecr"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/gar"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/ghcr"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/harbor"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/jfrog"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
)

type providerFactory struct {
	httpClient *http.Client
}

func (f providerFactory) httpClientFor(target runtime.TargetConfig) (*http.Client, error) {
	if f.httpClient != nil {
		return f.httpClient, nil
	}
	// Resolve the per-target HTTP client once so every provider honors any
	// configured custom-CA trust (for example a localhost registry:2 over TLS).
	// The resolved tls_mode is a low-cardinality value safe to surface to an
	// operator; a misconfigured CA bundle fails loudly here rather than silently
	// falling back to the system trust pool.
	httpClient, _, err := target.HTTPClient()
	if err != nil {
		return nil, fmt.Errorf("resolve OCI registry TLS client (tls_mode=%s): %w", target.TLSMode(), err)
	}
	return httpClient, nil
}

func (f providerFactory) Client(ctx context.Context, target runtime.TargetConfig) (runtime.RegistryClient, error) {
	httpClient, err := f.httpClientFor(target)
	if err != nil {
		return nil, err
	}
	switch target.Provider {
	case oci.ProviderDockerHub:
		return dockerhub.NewDistributionClient(ctx, dockerhub.Config{
			Repository: target.Repository,
			Username:   target.Username,
			Password:   target.Password,
			Client:     httpClient,
		})
	case oci.ProviderGHCR:
		return ghcr.NewDistributionClient(ctx, ghcr.Config{
			Repository:  target.Repository,
			Username:    target.Username,
			Password:    target.Password,
			BearerToken: target.BearerToken,
			Client:      httpClient,
		})
	case oci.ProviderJFrog:
		return jfrog.NewDistributionClient(jfrog.Config{
			BaseURL:       target.BaseURL,
			RepositoryKey: target.RepositoryKey,
			Username:      target.Username,
			Password:      target.Password,
			BearerToken:   target.BearerToken,
			Client:        httpClient,
		})
	case oci.ProviderECR:
		return newECRDistributionClient(ctx, target, httpClient)
	case oci.ProviderHarbor:
		return harbor.NewDistributionClient(harbor.Config{
			BaseURL:     target.Registry,
			Repository:  target.Repository,
			Username:    target.Username,
			Password:    target.Password,
			BearerToken: target.BearerToken,
			Client:      httpClient,
		})
	case oci.ProviderGoogleArtifactRegistry:
		return gar.NewDistributionClient(gar.Config{
			RegistryHost: target.Registry,
			Repository:   target.Repository,
			Username:     target.Username,
			Password:     target.Password,
			BearerToken:  target.BearerToken,
			Client:       httpClient,
		})
	case oci.ProviderAzureContainerRegistry:
		return acr.NewDistributionClient(acr.Config{
			RegistryHost: target.Registry,
			Repository:   target.Repository,
			Username:     target.Username,
			Password:     target.Password,
			BearerToken:  target.BearerToken,
			Client:       httpClient,
		})
	default:
		return nil, fmt.Errorf("unsupported OCI registry provider %q", target.Provider)
	}
}

func (f providerFactory) DiscoverRepositories(ctx context.Context, target runtime.TargetConfig) (runtime.RepositoryDiscovery, error) {
	switch target.Provider {
	case oci.ProviderECR:
		return f.discoverECRRepositories(ctx, target)
	case oci.ProviderGHCR:
		return f.discoverGHCRRepositories(ctx, target)
	default:
		return runtime.RepositoryDiscovery{}, fmt.Errorf("repository discovery is not supported for OCI registry provider %q", target.Provider)
	}
}

func (f providerFactory) discoverGHCRRepositories(ctx context.Context, target runtime.TargetConfig) (runtime.RepositoryDiscovery, error) {
	httpClient, err := f.httpClientFor(target)
	if err != nil {
		return runtime.RepositoryDiscovery{}, err
	}
	repos, truncated, err := ghcr.DiscoverOrgPackages(ctx, ghcr.DiscoverConfig{
		Org:         target.Org,
		APIBaseURL:  target.APIBaseURL,
		BearerToken: target.BearerToken,
		Username:    target.Username,
		Password:    target.Password,
		Client:      httpClient,
		Limit:       target.RepositoryLimit,
	})
	if err != nil {
		return runtime.RepositoryDiscovery{}, err
	}
	// GHCR mints repository-scoped pull tokens via https://ghcr.io/token, so
	// Client stays nil and each worker acquires a per-repository client through
	// ClientFactory.Client.
	return runtime.RepositoryDiscovery{
		Repositories: repos,
		Truncated:    truncated,
	}, nil
}

func (f providerFactory) discoverECRRepositories(ctx context.Context, target runtime.TargetConfig) (runtime.RepositoryDiscovery, error) {
	httpClient, err := f.httpClientFor(target)
	if err != nil {
		return runtime.RepositoryDiscovery{}, err
	}
	cfg, err := loadECRAWSConfig(ctx, target)
	if err != nil {
		return runtime.RepositoryDiscovery{}, err
	}
	ecrClient := awsecr.NewFromConfig(cfg)
	repos, truncated, err := ecr.DiscoverRepositories(ctx, ecrClient, target.RegistryID, target.RepositoryLimit)
	if err != nil {
		return runtime.RepositoryDiscovery{}, err
	}
	if len(repos) == 0 {
		return runtime.RepositoryDiscovery{
			Repositories: repos,
			Truncated:    truncated,
		}, nil
	}
	credentials, err := ecr.GetDistributionCredentials(ctx, ecrClient)
	if err != nil {
		return runtime.RepositoryDiscovery{}, err
	}
	host := ecrRegistryHost(target)
	distClient, err := ecr.NewDistributionClient(host, credentials.Username, credentials.Password, httpClient)
	if err != nil {
		return runtime.RepositoryDiscovery{}, err
	}
	client, err := wrapECRClient(host, target, distClient, ecrClient)
	if err != nil {
		return runtime.RepositoryDiscovery{}, err
	}
	return runtime.RepositoryDiscovery{
		Repositories: repos,
		Truncated:    truncated,
		Client:       client,
	}, nil
}

func newECRDistributionClient(ctx context.Context, target runtime.TargetConfig, httpClient *http.Client) (runtime.RegistryClient, error) {
	cfg, err := loadECRAWSConfig(ctx, target)
	if err != nil {
		return nil, err
	}
	ecrClient := awsecr.NewFromConfig(cfg)
	credentials, err := ecr.GetDistributionCredentials(ctx, ecrClient)
	if err != nil {
		return nil, err
	}
	host := ecrRegistryHost(target)
	distClient, err := ecr.NewDistributionClient(host, credentials.Username, credentials.Password, httpClient)
	if err != nil {
		return nil, err
	}
	return wrapECRClient(host, target, distClient, ecrClient)
}

func wrapECRClient(
	host string,
	target runtime.TargetConfig,
	distClient *distribution.Client,
	ecrClient ecr.BatchGetImageAPI,
) (runtime.RegistryClient, error) {
	if strings.EqualFold(oci.NormalizeRegistry(host), ecr.PublicRegistryHost) {
		return distClient, nil
	}
	return ecr.NewManifestClient(distClient, ecrClient, ecrRegistryID(target, host))
}

func ecrRegistryID(target runtime.TargetConfig, host string) string {
	if id := strings.TrimSpace(target.RegistryID); id != "" {
		return id
	}
	if id, ok := ecr.PrivateRegistryAccountID(host); ok {
		return id
	}
	return ""
}

func loadECRAWSConfig(ctx context.Context, target runtime.TargetConfig) (awsv2.Config, error) {
	options := make([]func(*awsconfig.LoadOptions) error, 0, 2)
	if target.Region != "" {
		options = append(options, awsconfig.WithRegion(target.Region))
	}
	if target.AWSProfile != "" {
		options = append(options, awsconfig.WithSharedConfigProfile(target.AWSProfile))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, options...)
	if err != nil {
		return awsv2.Config{}, fmt.Errorf("load AWS config for ECR: %w", err)
	}
	if target.AssumeRole != nil {
		cfg, err = ecr.AssumeScopeRole(ctx, cfg, target.AssumeRole.RoleARN, target.AssumeRole.ExternalID)
		if err != nil {
			return awsv2.Config{}, err
		}
	}
	return cfg, nil
}

func ecrRegistryHost(target runtime.TargetConfig) string {
	if target.RegistryHost != "" {
		return target.RegistryHost
	}
	return target.Registry
}
