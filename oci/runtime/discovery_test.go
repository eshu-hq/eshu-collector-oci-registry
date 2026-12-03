// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

type multiRepoStubClient struct {
	mu            sync.Mutex
	pingCalls     int
	pingErr       error
	tagsByRepo    map[string]distribution.TagListResponse
	tagErrByRepo  map[string]error
	manifest      distribution.ManifestResponse
	referrers     distribution.ReferrersResponse
	delayByRepo   map[string]time.Duration
	onListTags    func(ctx context.Context, repo string)
	inFlight      atomic.Int32
	maxInFlight   atomic.Int32
	listTagsCount atomic.Int32
}

func (c *multiRepoStubClient) Ping(context.Context) error {
	c.mu.Lock()
	c.pingCalls++
	err := c.pingErr
	c.mu.Unlock()
	return err
}

func (c *multiRepoStubClient) ListTags(ctx context.Context, repo string, _ int) (distribution.TagListResponse, error) {
	c.listTagsCount.Add(1)
	cur := c.inFlight.Add(1)
	for {
		prev := c.maxInFlight.Load()
		if cur <= prev || c.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer c.inFlight.Add(-1)

	if c.onListTags != nil {
		c.onListTags(ctx, repo)
	}
	if delay := c.delayByRepo[repo]; delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return distribution.TagListResponse{}, ctx.Err()
		}
	}
	if err := c.tagErrByRepo[repo]; err != nil {
		return distribution.TagListResponse{}, err
	}
	resp, ok := c.tagsByRepo[repo]
	if !ok {
		return distribution.TagListResponse{Complete: true}, nil
	}
	return distribution.TagListResponse{
		Tags:     append([]string(nil), resp.Tags...),
		Complete: resp.Complete,
	}, nil
}

func (c *multiRepoStubClient) GetManifest(_ context.Context, _, _ string) (distribution.ManifestResponse, error) {
	return c.manifest, nil
}

func (c *multiRepoStubClient) GetBlob(context.Context, string, string) (distribution.BlobResponse, error) {
	return distribution.BlobResponse{}, nil
}

func (c *multiRepoStubClient) ListReferrers(_ context.Context, _, _ string) (distribution.ReferrersResponse, error) {
	return c.referrers, nil
}

func discoveryTarget() TargetConfig {
	return TargetConfig{
		Provider:        oci.ProviderECR,
		Registry:        "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		Region:          "us-east-1",
		RegistryID:      "123456789012",
		TagLimit:        5,
		RepositoryLimit: 10,
		Visibility:      oci.VisibilityPrivate,
		AuthMode:        oci.AuthModeCredentialed,
		SourceURI:       "https://123456789012.dkr.ecr.us-east-1.amazonaws.com",
	}
}

func TestSourceScanClaimDiscoveryMultiRepoDeterministicAndConcurrent(t *testing.T) {
	t.Parallel()

	const claimScope = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com"
	manifest := distribution.ManifestResponse{
		Digest:    parityManifestDigest,
		MediaType: oci.MediaTypeOCIImageManifest,
		Body:      parityManifestBody(t),
		SizeBytes: 512,
	}
	repos := []string{"team/z-app", "team/empty-repo", "Team/A-App", "team/a-app", "team/trunc-repo", "team/m-app"}

	runScan := func() (ScanResult, *multiRepoStubClient) {
		client := &multiRepoStubClient{
			manifest: manifest,
			tagsByRepo: map[string]distribution.TagListResponse{
				"team/a-app":      {Tags: []string{"v1"}, Complete: true},
				"team/empty-repo": {Tags: nil, Complete: true},
				"team/m-app":      {Tags: []string{"v2"}, Complete: true},
				"team/trunc-repo": {Tags: []string{"v1"}, Complete: false},
				"team/z-app":      {Tags: []string{"v3"}, Complete: true},
			},
			delayByRepo: map[string]time.Duration{
				"team/a-app":      15 * time.Millisecond,
				"team/empty-repo": 1 * time.Millisecond,
				"team/m-app":      10 * time.Millisecond,
				"team/trunc-repo": 5 * time.Millisecond,
				"team/z-app":      2 * time.Millisecond,
			},
			referrers: distribution.ReferrersResponse{Referrers: []oci.Descriptor{{
				Digest:       parityReferrerDigest,
				MediaType:    oci.MediaTypeOCIImageManifest,
				SizeBytes:    128,
				ArtifactType: "application/vnd.in-toto+json",
			}}},
		}
		var logBuf bytes.Buffer
		source := Source{
			Config: Config{
				CollectorInstanceID: "ecr-discovery-test",
				Targets:             []TargetConfig{discoveryTarget()},
			},
			ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) {
				t.Fatal("ClientFactory.Client should not be called when discovery returns a shared client")
				return nil, nil
			}),
			RepositoryDiscoverer: RepositoryDiscovererFunc(func(context.Context, TargetConfig) (RepositoryDiscovery, error) {
				return RepositoryDiscovery{
					Repositories: repos,
					Truncated:    true,
					Client:       client,
				}, nil
			}),
			Logger: slog.New(slog.NewTextHandler(&logBuf, nil)),
			Clock:  func() time.Time { return parityObservedAt },
		}
		res, matched, err := source.ScanClaim(context.Background(), claimScope, "gen-multi-1", 11)
		if err != nil {
			t.Fatalf("ScanClaim() error = %v", err)
		}
		if !matched {
			t.Fatal("ScanClaim() matched = false, want true")
		}
		return res, client
	}

	first, client := runScan()
	second, client2 := runScan()

	if client.pingCalls != 1 {
		t.Fatalf("shared client Ping calls = %d, want 1", client.pingCalls)
	}
	if got := client.maxInFlight.Load(); got < 1 || got > discoveryWorkerConcurrency {
		t.Fatalf("first scan maxInFlight = %d, want in [1, %d]", got, discoveryWorkerConcurrency)
	}
	if got := client2.maxInFlight.Load(); got < 1 || got > discoveryWorkerConcurrency {
		t.Fatalf("second scan maxInFlight = %d, want in [1, %d]", got, discoveryWorkerConcurrency)
	}
	if first.ScopeID != claimScope {
		t.Fatalf("ScopeID = %q, want %q", first.ScopeID, claimScope)
	}
	if !reflect.DeepEqual(first.Facts, second.Facts) {
		t.Fatal("concurrent multi-repo scans produced different fact ordering")
	}
	if first.Generation.FreshnessHint != second.Generation.FreshnessHint {
		t.Fatalf("FreshnessHint differed across identical scans: %q != %q", first.Generation.FreshnessHint, second.Generation.FreshnessHint)
	}

	var repoIDs []string
	var repoTruncWarnings int
	var tagTruncWarnings int
	for _, fact := range first.Facts {
		if fact.SourceRef.ScopeID != claimScope {
			t.Fatalf("fact %q SourceRef.ScopeID = %q, want %q", fact.Kind, fact.SourceRef.ScopeID, claimScope)
		}
		if fact.SourceRef.GenerationID != "gen-multi-1" {
			t.Fatalf("fact %q GenerationID = %q, want gen-multi-1", fact.Kind, fact.SourceRef.GenerationID)
		}
		switch fact.Kind {
		case oci.FactKindRepository:
			repoIDs = append(repoIDs, fact.Payload["repository_id"].(string))
		case oci.FactKindWarning:
			switch fact.Payload["warning_code"] {
			case oci.WarningRepositoryListTruncated:
				repoTruncWarnings++
				if got := fact.Payload["repository_id"]; got != claimScope {
					t.Fatalf("repository_list_truncated repository_id = %#v, want %q", got, claimScope)
				}
				if got := fact.Payload["provider"]; got != string(oci.ProviderECR) {
					t.Fatalf("repository_list_truncated provider = %#v, want ecr", got)
				}
			case oci.WarningTagListTruncated:
				tagTruncWarnings++
				if got := fact.Payload["repository_id"]; got != claimScope+"/team/trunc-repo" {
					t.Fatalf("tag_list_truncated repository_id = %#v", got)
				}
			}
		}
	}
	wantRepoIDs := []string{
		claimScope + "/team/a-app",
		claimScope + "/team/empty-repo",
		claimScope + "/team/m-app",
		claimScope + "/team/trunc-repo",
		claimScope + "/team/z-app",
	}
	if !slices.Equal(repoIDs, wantRepoIDs) {
		t.Fatalf("repository fact order = %v, want %v", repoIDs, wantRepoIDs)
	}
	if repoTruncWarnings != 1 || tagTruncWarnings != 1 {
		t.Fatalf("warnings repoTrunc=%d tagTrunc=%d, want 1 and 1", repoTruncWarnings, tagTruncWarnings)
	}
}

func TestSourceScanClaimDiscoveryPerRepoClientAndEmptyAccount(t *testing.T) {
	t.Parallel()

	const claimScope = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com"
	var perRepoCalls atomic.Int32
	source := Source{
		Config: Config{
			CollectorInstanceID: "ecr-per-repo-test",
			Targets:             []TargetConfig{discoveryTarget()},
		},
		ClientFactory: ClientFactoryFunc(func(_ context.Context, target TargetConfig) (RegistryClient, error) {
			perRepoCalls.Add(1)
			return &multiRepoStubClient{}, nil
		}),
		RepositoryDiscoverer: RepositoryDiscovererFunc(func(context.Context, TargetConfig) (RepositoryDiscovery, error) {
			return RepositoryDiscovery{
				Repositories: []string{"repo-b", "repo-a"},
			}, nil
		}),
		Clock: func() time.Time { return parityObservedAt },
	}
	res, matched, err := source.ScanClaim(context.Background(), claimScope, "gen-2", 1)
	if err != nil || !matched {
		t.Fatalf("ScanClaim() = (%v, %v), want matched without error", matched, err)
	}
	if perRepoCalls.Load() != 2 {
		t.Fatalf("per-repo ClientFactory calls = %d, want 2", perRepoCalls.Load())
	}
	if len(res.Facts) != 2 {
		t.Fatalf("facts = %d, want 2 empty-repo repository facts", len(res.Facts))
	}

	// Empty account (0 repos) succeeds cleanly with 0 facts and zero client calls.
	emptySource := Source{
		Config: Config{
			CollectorInstanceID: "ecr-empty-test",
			Targets:             []TargetConfig{discoveryTarget()},
		},
		ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) {
			t.Fatal("ClientFactory should not be called for 0 discovered repositories")
			return nil, nil
		}),
		RepositoryDiscoverer: RepositoryDiscovererFunc(func(context.Context, TargetConfig) (RepositoryDiscovery, error) {
			return RepositoryDiscovery{}, nil
		}),
		Clock: func() time.Time { return parityObservedAt },
	}
	emptyRes, ok, err := emptySource.Next(context.Background())
	if err != nil || !ok {
		t.Fatalf("Next(empty) = (%v, %v), want (true, nil)", ok, err)
	}
	if len(emptyRes.Facts) != 0 || emptyRes.Generation.FreshnessHint == "" {
		t.Fatalf("emptyRes = facts:%d hint:%q", len(emptyRes.Facts), emptyRes.Generation.FreshnessHint)
	}
}

func TestSourceScanClaimDiscoveryCancelsSiblingsOnError(t *testing.T) {
	t.Parallel()

	const claimScope = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com"
	slowStarted := make(chan struct{})
	siblingCanceled := make(chan struct{}, 1)
	client := &multiRepoStubClient{
		tagErrByRepo: map[string]error{
			"repo-fail": errors.New("fatal boom"),
		},
		onListTags: func(ctx context.Context, repo string) {
			switch repo {
			case "repo-slow":
				close(slowStarted)
				<-ctx.Done()
				select {
				case siblingCanceled <- struct{}{}:
				default:
				}
			case "repo-fail":
				select {
				case <-slowStarted:
				case <-ctx.Done():
				}
			}
		},
	}

	type combinedFactory struct {
		ClientFactoryFunc
		RepositoryDiscovererFunc
	}
	factory := combinedFactory{
		ClientFactoryFunc: func(context.Context, TargetConfig) (RegistryClient, error) { return client, nil },
		RepositoryDiscovererFunc: func(context.Context, TargetConfig) (RepositoryDiscovery, error) {
			return RepositoryDiscovery{
				Repositories: []string{"repo-fail", "repo-slow"},
				Client:       client,
			}, nil
		},
	}

	source := Source{
		Config: Config{
			CollectorInstanceID: "ecr-cancel-test",
			Targets:             []TargetConfig{discoveryTarget()},
		},
		ClientFactory: factory,
		Clock:         func() time.Time { return parityObservedAt },
	}
	_, _, err := source.ScanClaim(context.Background(), claimScope, "gen-err", 1)
	if err == nil || !strings.Contains(err.Error(), "fatal boom") {
		t.Fatalf("ScanClaim() error = %v, want fatal boom", err)
	}
	select {
	case <-siblingCanceled:
	case <-time.After(time.Second):
		t.Fatal("sibling worker context was not canceled after fatal error")
	}
}

func TestDiscoveryFreshnessHintDetectsEmptyRepoAndTruncationChanges(t *testing.T) {
	t.Parallel()

	const claimScope = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com"
	scanWith := func(repos []string, truncated bool, observedAt time.Time) string {
		t.Helper()
		source := Source{
			Config: Config{
				CollectorInstanceID: "ecr-freshness-test",
				Targets:             []TargetConfig{discoveryTarget()},
			},
			ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) {
				return &multiRepoStubClient{}, nil
			}),
			RepositoryDiscoverer: RepositoryDiscovererFunc(func(context.Context, TargetConfig) (RepositoryDiscovery, error) {
				return RepositoryDiscovery{
					Repositories: repos,
					Truncated:    truncated,
					Client:       &multiRepoStubClient{},
				}, nil
			}),
			Clock: func() time.Time { return observedAt },
		}
		res, matched, err := source.ScanClaim(context.Background(), claimScope, "gen-f", 1)
		if err != nil || !matched {
			t.Fatalf("ScanClaim() = (%t, %v)", matched, err)
		}
		return res.Generation.FreshnessHint
	}

	base := scanWith([]string{"repo-a"}, false, parityObservedAt)
	laterTick := scanWith([]string{"repo-a"}, false, parityObservedAt.Add(time.Hour))
	if base != laterTick {
		t.Fatalf("freshness hint changed with timestamp only: %q != %q", base, laterTick)
	}
	withAddedEmptyRepo := scanWith([]string{"repo-a", "repo-empty"}, false, parityObservedAt)
	if base == withAddedEmptyRepo {
		t.Fatal("freshness hint did not change when an empty 0-tag repository was added")
	}
	withTruncation := scanWith([]string{"repo-a"}, true, parityObservedAt)
	if base == withTruncation {
		t.Fatal("freshness hint did not change when repository_list_truncated flipped")
	}
}

func TestSourceScanClaimDiscoveryErrorPaths(t *testing.T) {
	t.Parallel()

	const claimScope = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com"
	noDiscoverer := Source{
		Config: Config{
			CollectorInstanceID: "ecr-err-test",
			Targets:             []TargetConfig{discoveryTarget()},
		},
		ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) {
			return &multiRepoStubClient{}, nil
		}),
	}
	if _, _, err := noDiscoverer.ScanClaim(context.Background(), claimScope, "gen-1", 1); err == nil || !strings.Contains(err.Error(), "repository discoverer is required") {
		t.Fatalf("missing discoverer error = %v", err)
	}

	pingFail := Source{
		Config: Config{
			CollectorInstanceID: "ecr-err-test",
			Targets:             []TargetConfig{discoveryTarget()},
		},
		ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) {
			return &multiRepoStubClient{}, nil
		}),
		RepositoryDiscoverer: RepositoryDiscovererFunc(func(context.Context, TargetConfig) (RepositoryDiscovery, error) {
			return RepositoryDiscovery{
				Repositories: []string{"repo-a"},
				Client:       &multiRepoStubClient{pingErr: errors.New("ping denied")},
			}, nil
		}),
	}
	if _, _, err := pingFail.ScanClaim(context.Background(), claimScope, "gen-1", 1); err == nil || !strings.Contains(err.Error(), "ping OCI registry") {
		t.Fatalf("ping error = %v", err)
	}

	discoverFail := Source{
		Config: Config{
			CollectorInstanceID: "ecr-err-test",
			Targets:             []TargetConfig{discoveryTarget()},
		},
		ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) {
			return &multiRepoStubClient{}, nil
		}),
		RepositoryDiscoverer: RepositoryDiscovererFunc(func(context.Context, TargetConfig) (RepositoryDiscovery, error) {
			return RepositoryDiscovery{}, errors.New("sts denied")
		}),
	}
	if _, _, err := discoverFail.ScanClaim(context.Background(), claimScope, "gen-1", 1); err == nil || !strings.Contains(err.Error(), "discover OCI repositories") {
		t.Fatalf("discover error = %v", err)
	}
}
