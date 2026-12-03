// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	awsecr "github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/smithy-go"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
)

type fakeDescribeRepositoriesClient struct {
	pages  []*awsecr.DescribeRepositoriesOutput
	err    error
	inputs []*awsecr.DescribeRepositoriesInput
}

func (f *fakeDescribeRepositoriesClient) DescribeRepositories(
	_ context.Context,
	params *awsecr.DescribeRepositoriesInput,
	_ ...func(*awsecr.Options),
) (*awsecr.DescribeRepositoriesOutput, error) {
	f.inputs = append(f.inputs, params)
	if f.err != nil {
		return nil, f.err
	}
	idx := len(f.inputs) - 1
	if idx >= len(f.pages) {
		return &awsecr.DescribeRepositoriesOutput{}, nil
	}
	return f.pages[idx], nil
}

func repoEntries(names ...string) []ecrtypes.Repository {
	out := make([]ecrtypes.Repository, 0, len(names))
	for _, name := range names {
		out = append(out, ecrtypes.Repository{RepositoryName: awsv2.String(name)})
	}
	return out
}

func TestDiscoverRepositoriesPaginatesSortsAndDeduplicates(t *testing.T) {
	t.Parallel()

	client := &fakeDescribeRepositoriesClient{
		pages: []*awsecr.DescribeRepositoriesOutput{
			{
				Repositories: repoEntries("team/z-svc", " /team/a-svc/ ", "", "team/a-svc"),
				NextToken:    awsv2.String("page-2"),
			},
			{
				Repositories: repoEntries("team/m-svc", "team/z-svc"),
			},
		},
	}

	repos, truncated, err := DiscoverRepositories(context.Background(), client, "123456789012", 10)
	if err != nil {
		t.Fatalf("DiscoverRepositories() error = %v", err)
	}
	if truncated {
		t.Fatal("truncated = true, want false")
	}
	want := []string{"team/a-svc", "team/m-svc", "team/z-svc"}
	if !slices.Equal(repos, want) {
		t.Fatalf("repos = %v, want %v", repos, want)
	}
	if len(client.inputs) != 2 {
		t.Fatalf("DescribeRepositories calls = %d, want 2", len(client.inputs))
	}
	if got := awsv2.ToString(client.inputs[0].RegistryId); got != "123456789012" {
		t.Fatalf("RegistryId = %q, want 123456789012", got)
	}
	if got := awsv2.ToString(client.inputs[1].NextToken); got != "page-2" {
		t.Fatalf("second page NextToken = %q, want page-2", got)
	}
}

func TestDiscoverRepositoriesEmptyAndNilOutput(t *testing.T) {
	t.Parallel()

	emptyClient := &fakeDescribeRepositoriesClient{
		pages: []*awsecr.DescribeRepositoriesOutput{{}},
	}
	repos, truncated, err := DiscoverRepositories(context.Background(), emptyClient, "", 500)
	if err != nil || truncated || len(repos) != 0 {
		t.Fatalf("empty = (%v, %t, %v), want ([], false, nil)", repos, truncated, err)
	}

	nilOutputClient := &fakeDescribeRepositoriesClient{
		pages: []*awsecr.DescribeRepositoriesOutput{nil},
	}
	repos, truncated, err = DiscoverRepositories(context.Background(), nilOutputClient, "", 500)
	if err != nil || truncated || len(repos) != 0 {
		t.Fatalf("nil output = (%v, %t, %v), want ([], false, nil)", repos, truncated, err)
	}
}

func TestDiscoverRepositoriesTruncationCases(t *testing.T) {
	t.Parallel()

	t.Run("more than limit on one page", func(t *testing.T) {
		t.Parallel()
		client := &fakeDescribeRepositoriesClient{
			pages: []*awsecr.DescribeRepositoriesOutput{{
				Repositories: repoEntries("repo-c", "repo-a", "repo-b"),
			}},
		}
		repos, truncated, err := DiscoverRepositories(context.Background(), client, "123456789012", 2)
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if !truncated {
			t.Fatal("truncated = false, want true")
		}
		if want := []string{"repo-a", "repo-b"}; !slices.Equal(repos, want) {
			t.Fatalf("repos = %v, want %v", repos, want)
		}
	})

	t.Run("exact limit with next token", func(t *testing.T) {
		t.Parallel()
		client := &fakeDescribeRepositoriesClient{
			pages: []*awsecr.DescribeRepositoriesOutput{{
				Repositories: repoEntries("repo-b", "repo-a"),
				NextToken:    awsv2.String("more"),
			}},
		}
		repos, truncated, err := DiscoverRepositories(context.Background(), client, "123456789012", 2)
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if !truncated {
			t.Fatal("truncated = false, want true")
		}
		if len(client.inputs) != 1 {
			t.Fatalf("calls = %d, want 1", len(client.inputs))
		}
		if want := []string{"repo-a", "repo-b"}; !slices.Equal(repos, want) {
			t.Fatalf("repos = %v, want %v", repos, want)
		}
	})

	t.Run("exact limit without next token is complete", func(t *testing.T) {
		t.Parallel()
		client := &fakeDescribeRepositoriesClient{
			pages: []*awsecr.DescribeRepositoriesOutput{{
				Repositories: repoEntries("repo-b", "repo-a"),
			}},
		}
		repos, truncated, err := DiscoverRepositories(context.Background(), client, "123456789012", 2)
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if truncated {
			t.Fatal("truncated = true, want false")
		}
		if want := []string{"repo-a", "repo-b"}; !slices.Equal(repos, want) {
			t.Fatalf("repos = %v, want %v", repos, want)
		}
	})

	t.Run("non-progressing page stops as truncated", func(t *testing.T) {
		t.Parallel()
		client := &fakeDescribeRepositoriesClient{
			pages: []*awsecr.DescribeRepositoriesOutput{
				{Repositories: repoEntries("repo-a"), NextToken: awsv2.String("tok-1")},
				{Repositories: repoEntries("repo-a"), NextToken: awsv2.String("tok-2")},
			},
		}
		repos, truncated, err := DiscoverRepositories(context.Background(), client, "123456789012", 10)
		if err != nil || !truncated || !slices.Equal(repos, []string{"repo-a"}) {
			t.Fatalf("got (%v, %t, %v), want ([repo-a], true, nil)", repos, truncated, err)
		}
	})

	t.Run("repeated token stops as truncated", func(t *testing.T) {
		t.Parallel()
		client := &fakeDescribeRepositoriesClient{
			pages: []*awsecr.DescribeRepositoriesOutput{
				{Repositories: repoEntries("repo-a"), NextToken: awsv2.String("loop")},
				{Repositories: repoEntries("repo-b"), NextToken: awsv2.String("loop")},
			},
		}
		repos, truncated, err := DiscoverRepositories(context.Background(), client, "123456789012", 10)
		if err != nil || !truncated || !slices.Equal(repos, []string{"repo-a", "repo-b"}) {
			t.Fatalf("got (%v, %t, %v), want ([repo-a repo-b], true, nil)", repos, truncated, err)
		}
	})

	t.Run("max pages cap stops as truncated", func(t *testing.T) {
		t.Parallel()
		pages := make([]*awsecr.DescribeRepositoriesOutput, 0, maxDescribeRepositoriesPages+1)
		for i := range maxDescribeRepositoriesPages + 1 {
			pages = append(pages, &awsecr.DescribeRepositoriesOutput{
				Repositories: repoEntries("repo-" + string(rune('a'+(i%26))) + "-" + string(rune('0'+(i/26)))),
				NextToken:    awsv2.String("tok-" + string(rune('a'+(i%26))) + "-" + string(rune('0'+(i/26)))),
			})
		}
		client := &fakeDescribeRepositoriesClient{pages: pages}
		repos, truncated, err := DiscoverRepositories(context.Background(), client, "123456789012", 500)
		if err != nil || !truncated || len(repos) != maxDescribeRepositoriesPages {
			t.Fatalf("got (len=%d, %t, %v), want (len=%d, true, nil)", len(repos), truncated, err, maxDescribeRepositoriesPages)
		}
	})
}

func TestDiscoverRepositoriesValidationAndErrorWrapping(t *testing.T) {
	t.Parallel()

	if _, _, err := DiscoverRepositories(context.Background(), nil, "123456789012", 10); err == nil {
		t.Fatal("nil client error = nil")
	}
	if _, _, err := DiscoverRepositories(context.Background(), &fakeDescribeRepositoriesClient{}, "123456789012", 0); err == nil {
		t.Fatal("zero limit error = nil")
	}

	client := &fakeDescribeRepositoriesClient{
		err: &smithy.GenericAPIError{
			Code:    "AccessDeniedException",
			Message: "arn:aws:iam::123456789012:role/secret not authorized",
			Fault:   smithy.FaultClient,
		},
	}
	_, _, err := DiscoverRepositories(context.Background(), client, "123456789012", 10)
	if err == nil {
		t.Fatal("error = nil, want classified failure")
	}
	var regErr regfail.RegistryFailure
	if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureAuthDenied {
		t.Fatalf("error = %v, want RegistryFailureAuthDenied", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("error leaked raw AWS message: %q", err.Error())
	}
}
