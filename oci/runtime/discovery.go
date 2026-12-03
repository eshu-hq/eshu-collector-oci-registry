// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/stableid"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

const discoveryWorkerConcurrency = 4

// RepositoryDiscovery holds the bounded list of repositories discovered for a
// multi-repository target.
type RepositoryDiscovery struct {
	Repositories []string
	Truncated    bool
	// Client, when non-nil, is a shared RegistryClient minted from the same
	// discovery session (for example, one ECR STS AssumeRole +
	// GetAuthorizationToken per claim). When nil, each discovered repository
	// requests a client from ClientFactory (for example, providers that mint
	// per-repository pull tokens).
	Client RegistryClient
}

// RepositoryDiscoverer enumerates repositories for a multi-repository target.
// A ClientFactory may also implement RepositoryDiscoverer so one provider
// factory owns both single-repo and multi-repo sessions.
type RepositoryDiscoverer interface {
	DiscoverRepositories(context.Context, TargetConfig) (RepositoryDiscovery, error)
}

// RepositoryDiscovererFunc adapts a function into a RepositoryDiscoverer.
type RepositoryDiscovererFunc func(context.Context, TargetConfig) (RepositoryDiscovery, error)

// DiscoverRepositories enumerates repositories for one target.
func (f RepositoryDiscovererFunc) DiscoverRepositories(ctx context.Context, target TargetConfig) (RepositoryDiscovery, error) {
	return f(ctx, target)
}

type repoScanResult struct {
	facts            []sdk.Fact
	refDigests       []ociReferenceDigest
	tagListTruncated bool
}

func (s *Source) repositoryDiscoverer() RepositoryDiscoverer {
	if s.RepositoryDiscoverer != nil {
		return s.RepositoryDiscoverer
	}
	if discoverer, ok := s.ClientFactory.(RepositoryDiscoverer); ok {
		return discoverer
	}
	return nil
}

func (s *Source) scanDiscoveryTarget(ctx context.Context, config Config, target TargetConfig, generationID string) (ScanResult, error) {
	start := time.Now()
	discoverer := s.repositoryDiscoverer()
	if discoverer == nil {
		return ScanResult{}, fmt.Errorf("OCI registry repository discoverer is required")
	}

	discovery, err := discoverer.DiscoverRepositories(ctx, target)
	if err != nil {
		return ScanResult{}, fmt.Errorf("discover OCI repositories: %w", err)
	}

	repos, repoListTruncated := normalizeDiscoveredRepositories(discovery.Repositories, target.RepositoryLimit, discovery.Truncated)
	scopeID, err := target.ScopeID()
	if err != nil {
		return ScanResult{}, err
	}
	observedAt := s.now()
	generation := s.discoveryGeneration(target, observedAt, repos, generationID)

	if len(repos) > 0 && discovery.Client != nil {
		if err := discovery.Client.Ping(ctx); err != nil {
			return ScanResult{}, fmt.Errorf("ping OCI registry: %w", err)
		}
	}

	results, err := s.scanDiscoveredRepositories(ctx, discovery.Client, target, scopeID, config.CollectorInstanceID, generation.ID, observedAt, repos)
	if err != nil {
		return ScanResult{}, err
	}

	var facts []sdk.Fact
	var refDigests []ociReferenceDigest
	anyTagListTruncated := false
	for _, result := range results {
		facts = append(facts, result.facts...)
		refDigests = append(refDigests, result.refDigests...)
		if result.tagListTruncated {
			anyTagListTruncated = true
		}
	}

	if repoListTruncated {
		warning, warningErr := oci.NewWarningEnvelope(oci.WarningObservation{
			WarningKey:          oci.WarningRepositoryListTruncated + ":" + scopeID,
			WarningCode:         oci.WarningRepositoryListTruncated,
			Severity:            oci.SeverityInfo,
			Message:             "registry repository list exceeded the configured bounded collection window",
			ScopeID:             scopeID,
			Provider:            target.Provider,
			Registry:            target.Registry,
			GenerationID:        generation.ID,
			CollectorInstanceID: config.CollectorInstanceID,
			FencingToken:        target.FencingToken,
			ObservedAt:          observedAt,
			SourceURI:           target.SourceURI,
		})
		if warningErr != nil {
			return ScanResult{}, warningErr
		}
		facts = append(facts, warning)
	}

	generation.FreshnessHint = ociDiscoveryScanFreshnessHint(repos, refDigests, facts, anyTagListTruncated, repoListTruncated)
	if s.Logger != nil {
		s.Logger.InfoContext(
			ctx, "OCI registry discovery scan completed",
			slog.String("phase", "discovery"),
			slog.String("scope_id", scopeID),
			slog.String("generation_id", generation.ID),
			slog.String("provider", string(target.Provider)),
			slog.String("tls_mode", string(target.TLSMode())),
			slog.Int("repository_count", len(repos)),
			slog.Bool("repository_list_truncated", repoListTruncated),
			slog.Int("fact_count", len(facts)),
			slog.Float64("duration_seconds", time.Since(start).Seconds()),
		)
	}
	return ScanResult{
		ScopeID:    scopeID,
		ScopeKind:  ScopeKindContainerRegistryRepository,
		Generation: generation,
		Facts:      facts,
	}, nil
}

func (s *Source) scanDiscoveredRepositories(
	ctx context.Context,
	sharedClient RegistryClient,
	target TargetConfig,
	scopeID string,
	collectorInstanceID string,
	generationID string,
	observedAt time.Time,
	repos []string,
) ([]repoScanResult, error) {
	if len(repos) == 0 {
		return nil, nil
	}

	results := make([]repoScanResult, len(repos))
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		nextIndex atomic.Int64
		errOnce   sync.Once
		firstErr  error
		wg        sync.WaitGroup
	)
	recordErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	workers := min(discoveryWorkerConcurrency, len(repos))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if workerCtx.Err() != nil {
					return
				}
				idx := int(nextIndex.Add(1) - 1)
				if idx >= len(repos) {
					return
				}
				repoResult, err := s.scanDiscoveredRepository(
					workerCtx,
					sharedClient,
					target,
					scopeID,
					collectorInstanceID,
					generationID,
					observedAt,
					repos[idx],
				)
				if err != nil {
					recordErr(err)
					return
				}
				results[idx] = repoResult
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func (s *Source) scanDiscoveredRepository(
	ctx context.Context,
	sharedClient RegistryClient,
	target TargetConfig,
	scopeID string,
	collectorInstanceID string,
	generationID string,
	observedAt time.Time,
	repository string,
) (repoScanResult, error) {
	if err := ctx.Err(); err != nil {
		return repoScanResult{}, err
	}
	repoTarget := target
	repoTarget.Repository = repository
	repoTarget.Org = ""
	repoTarget.DiscoverRepositories = false
	repoTarget.ScopeIDOverride = scopeID

	client := sharedClient
	if client == nil {
		var err error
		client, err = s.ClientFactory.Client(ctx, repoTarget)
		if err != nil {
			return repoScanResult{}, fmt.Errorf("create OCI registry client: %w", err)
		}
		if err := client.Ping(ctx); err != nil {
			return repoScanResult{}, fmt.Errorf("ping OCI registry: %w", err)
		}
	}

	tags, tagListTruncated, err := s.listReferences(ctx, client, repoTarget)
	if err != nil {
		return repoScanResult{}, err
	}
	facts, refDigests, err := s.buildFacts(ctx, client, repoTarget, collectorInstanceID, generationID, observedAt, tags)
	if err != nil {
		return repoScanResult{}, err
	}
	if tagListTruncated {
		warning, warningErr := s.warningFact(
			repoTarget,
			collectorInstanceID,
			generationID,
			observedAt,
			oci.WarningTagListTruncated,
			"repository tag list exceeded the configured bounded collection window",
			"",
		)
		if warningErr != nil {
			return repoScanResult{}, warningErr
		}
		facts = append(facts, warning)
	}
	return repoScanResult{
		facts:            facts,
		refDigests:       refDigests,
		tagListTruncated: tagListTruncated,
	}, nil
}

func normalizeDiscoveredRepositories(raw []string, limit int, truncated bool) ([]string, bool) {
	repos := make([]string, 0, len(raw))
	for _, repo := range raw {
		trimmed := strings.ToLower(strings.Trim(strings.TrimSpace(repo), "/"))
		if trimmed != "" {
			repos = append(repos, trimmed)
		}
	}
	slices.Sort(repos)
	repos = slices.Compact(repos)
	if limit > 0 && len(repos) > limit {
		repos = repos[:limit]
		truncated = true
	}
	return repos, truncated
}

func (s *Source) discoveryGeneration(target TargetConfig, observedAt time.Time, repositories []string, generationID string) Generation {
	generationID = strings.TrimSpace(generationID)
	if generationID == "" {
		input := map[string]any{
			"provider":     string(target.Provider),
			"registry":     oci.NormalizeRegistry(target.Registry),
			"repositories": repositories,
			"observed":     observedAt.UTC().Format(time.RFC3339Nano),
		}
		if target.Org != "" {
			input["org"] = target.Org
		}
		fingerprint := stableid.StableID("OCIRegistryGeneration", input)
		generationID = "oci-registry:" + fingerprint
	}
	return Generation{
		ID:              generationID,
		ObservedAt:      observedAt,
		TrustedDeletion: target.AllowEmptySuccessor || s.Config.AllowEmptySuccessor,
	}
}
