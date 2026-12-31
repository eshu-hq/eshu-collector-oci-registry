// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

const (
	maxDescribeImagesPageSize = 1000
	maxDescribeImagesPages    = 16
	maxRecentTagLimit         = 100
)

// DescribeImagesAPI is the narrow Amazon ECR API used to enumerate tagged
// images with their push timestamps so tag truncation prioritizes recently
// pushed tags over lexicographical /v2/<repo>/tags/list order.
type DescribeImagesAPI interface {
	DescribeImages(
		ctx context.Context,
		params *ecr.DescribeImagesInput,
		optFns ...func(*ecr.Options),
	) (*ecr.DescribeImagesOutput, error)
}

type rankedECRTag struct {
	tag      string
	pushedAt time.Time
}

// ListRecentTags paginates ECR DescribeImages (tagged images only) up to
// bounded page limits and returns at most limit unique tags ordered by
// imagePushedAt descending (tie-breaking ascending by tag name). Complete is
// true only when pagination reached the end without hitting page caps or
// non-progressing tokens and total unique tags did not exceed limit.
func ListRecentTags(
	ctx context.Context,
	client DescribeImagesAPI,
	registryID string,
	repository string,
	limit int,
) (distribution.TagListResponse, error) {
	if client == nil {
		return distribution.TagListResponse{}, fmt.Errorf("ecr describe images client is required")
	}
	repository = strings.Trim(strings.TrimSpace(repository), "/")
	if repository == "" {
		return distribution.TagListResponse{}, fmt.Errorf("ecr repository is required")
	}
	if limit <= 0 || limit > maxRecentTagLimit {
		return distribution.TagListResponse{}, fmt.Errorf("OCI tag list limit must be between 1 and %d", maxRecentTagLimit)
	}

	registryID = strings.TrimSpace(registryID)
	pushedByTag := make(map[string]time.Time)
	visitedTokens := make(map[string]struct{})
	var nextToken *string
	paginationComplete := false

	for page := 0; page < maxDescribeImagesPages; page++ {
		input := &ecr.DescribeImagesInput{
			RepositoryName: awsv2.String(repository),
			MaxResults:     awsv2.Int32(maxDescribeImagesPageSize),
			NextToken:      nextToken,
			Filter: &types.DescribeImagesFilter{
				TagStatus: types.TagStatusTagged,
			},
		}
		if registryID != "" {
			input.RegistryId = awsv2.String(registryID)
		}

		output, err := client.DescribeImages(ctx, input)
		if err != nil {
			return distribution.TagListResponse{}, fmt.Errorf("describe ecr images: %w", safeAWSError(ctx, "ecr", "describe_images", err))
		}
		if output == nil {
			paginationComplete = true
			break
		}

		before := len(pushedByTag)
		for _, detail := range output.ImageDetails {
			var pushed time.Time
			if detail.ImagePushedAt != nil {
				pushed = detail.ImagePushedAt.UTC()
			}
			for _, rawTag := range detail.ImageTags {
				tag := strings.TrimSpace(rawTag)
				if tag == "" {
					continue
				}
				if existing, seen := pushedByTag[tag]; !seen || pushed.After(existing) {
					pushedByTag[tag] = pushed
				}
			}
		}

		token := strings.TrimSpace(awsv2.ToString(output.NextToken))
		if token == "" {
			paginationComplete = true
			break
		}
		if len(output.ImageDetails) == 0 && len(pushedByTag) == before {
			break
		}
		if _, dup := visitedTokens[token]; dup {
			break
		}
		visitedTokens[token] = struct{}{}
		nextToken = awsv2.String(token)
	}

	ranked := make([]rankedECRTag, 0, len(pushedByTag))
	for tag, pushed := range pushedByTag {
		ranked = append(ranked, rankedECRTag{tag: tag, pushedAt: pushed})
	}
	slices.SortFunc(ranked, func(a, b rankedECRTag) int {
		if a.pushedAt.After(b.pushedAt) {
			return -1
		}
		if b.pushedAt.After(a.pushedAt) {
			return 1
		}
		return cmp.Compare(a.tag, b.tag)
	})

	truncated := !paginationComplete
	if len(ranked) > limit {
		ranked = ranked[:limit]
		truncated = true
	}
	tags := make([]string, len(ranked))
	for i, item := range ranked {
		tags[i] = item.tag
	}
	return distribution.TagListResponse{
		Tags:     tags,
		Complete: !truncated,
	}, nil
}
