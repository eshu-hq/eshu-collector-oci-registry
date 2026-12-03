// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"fmt"
	"slices"
	"strings"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
)

const (
	maxDescribeRepositoriesPageSize = 1000
	maxDescribeRepositoriesPages    = 32
)

// DescribeRepositoriesAPI is the narrow ECR API used to enumerate repositories
// in one registry.
type DescribeRepositoriesAPI interface {
	DescribeRepositories(
		ctx context.Context,
		params *ecr.DescribeRepositoriesInput,
		optFns ...func(*ecr.Options),
	) (*ecr.DescribeRepositoriesOutput, error)
}

// DiscoverRepositories paginates DescribeRepositories and returns sorted,
// deduplicated repository names capped to limit. Truncated is true whenever
// additional repositories exist beyond limit or pagination cannot prove
// completeness.
func DiscoverRepositories(
	ctx context.Context,
	client DescribeRepositoriesAPI,
	registryID string,
	limit int,
) ([]string, bool, error) {
	if client == nil {
		return nil, false, fmt.Errorf("ecr discovery client is required")
	}
	if limit <= 0 {
		return nil, false, fmt.Errorf("ecr repository limit must be positive")
	}

	registryID = strings.TrimSpace(registryID)
	seen := make(map[string]struct{})
	repos := make([]string, 0)
	visitedTokens := make(map[string]struct{})
	var nextToken *string

	for page := 0; page < maxDescribeRepositoriesPages; page++ {
		remaining := limit - len(repos)
		pageSize := int32(maxDescribeRepositoriesPageSize)
		if remaining > 0 && remaining < maxDescribeRepositoriesPageSize {
			pageSize = int32(remaining + 1) // #nosec G115 -- remaining is bounded to [1, maxDescribeRepositoriesPageSize-1]
		}
		input := &ecr.DescribeRepositoriesInput{
			MaxResults: awsv2.Int32(pageSize),
			NextToken:  nextToken,
		}
		if registryID != "" {
			input.RegistryId = awsv2.String(registryID)
		}

		output, err := client.DescribeRepositories(ctx, input)
		if err != nil {
			return nil, false, fmt.Errorf("describe ecr repositories: %w", safeAWSError(ctx, "ecr", "describe_repositories", err))
		}
		if output == nil {
			slices.Sort(repos)
			return repos, false, nil
		}

		before := len(repos)
		for _, repository := range output.Repositories {
			name := strings.Trim(strings.TrimSpace(awsv2.ToString(repository.RepositoryName)), "/")
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			repos = append(repos, name)
		}

		if len(repos) > limit {
			slices.Sort(repos)
			return repos[:limit], true, nil
		}

		token := strings.TrimSpace(awsv2.ToString(output.NextToken))
		if token == "" {
			slices.Sort(repos)
			return repos, false, nil
		}
		if len(repos) >= limit || len(repos) == before {
			slices.Sort(repos)
			return repos, true, nil
		}
		if _, dup := visitedTokens[token]; dup {
			slices.Sort(repos)
			return repos, true, nil
		}
		visitedTokens[token] = struct{}{}
		nextToken = awsv2.String(token)
	}

	slices.Sort(repos)
	return repos, true, nil
}
