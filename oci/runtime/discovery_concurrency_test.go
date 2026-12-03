// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestSourceScanClaimDiscoveryWorkerConcurrencyBound(t *testing.T) {
	t.Parallel()

	const claimScope = "oci-registry://123456789012.dkr.ecr.us-east-1.amazonaws.com"
	repos := []string{"r0", "r1", "r2", "r3", "r4", "r5", "r6", "r7", "r8", "r9"}
	allAtPeak := make(chan struct{})
	release := make(chan struct{})
	var arrived atomic.Int32
	client := &multiRepoStubClient{
		onListTags: func(ctx context.Context, _ string) {
			if arrived.Add(1) == discoveryWorkerConcurrency {
				close(allAtPeak)
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
		},
	}
	source := Source{
		Config: Config{
			CollectorInstanceID: "ecr-bound-test",
			Targets:             []TargetConfig{discoveryTarget()},
		},
		ClientFactory: ClientFactoryFunc(func(context.Context, TargetConfig) (RegistryClient, error) {
			return client, nil
		}),
		RepositoryDiscoverer: RepositoryDiscovererFunc(func(context.Context, TargetConfig) (RepositoryDiscovery, error) {
			return RepositoryDiscovery{Repositories: repos, Client: client}, nil
		}),
		Clock: func() time.Time { return parityObservedAt },
	}

	done := make(chan error, 1)
	go func() {
		_, matched, err := source.ScanClaim(context.Background(), claimScope, "gen-bound", 1)
		if err == nil && !matched {
			err = errors.New("expected matched=true")
		}
		done <- err
	}()

	select {
	case <-allAtPeak:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatalf("timed out waiting for %d concurrent workers (arrived=%d)", discoveryWorkerConcurrency, arrived.Load())
	}
	if cur := client.inFlight.Load(); cur != discoveryWorkerConcurrency {
		close(release)
		t.Fatalf("inFlight at barrier = %d, want %d", cur, discoveryWorkerConcurrency)
	}
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("ScanClaim() error = %v", err)
	}
	if got := client.listTagsCount.Load(); got != int32(len(repos)) {
		t.Fatalf("listTagsCount = %d, want %d", got, len(repos))
	}
	if peak := client.maxInFlight.Load(); peak != discoveryWorkerConcurrency {
		t.Fatalf("maxInFlight = %d, want exactly %d", peak, discoveryWorkerConcurrency)
	}
}
