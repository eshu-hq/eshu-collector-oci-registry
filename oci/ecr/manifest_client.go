// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	awsecr "github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

const batchGetImageOperation = "batch_get_image"

// BatchGetImageAPI is the narrow ECR API used to fetch image manifests along
// with their canonical registry digests.
type BatchGetImageAPI interface {
	BatchGetImage(
		ctx context.Context,
		params *awsecr.BatchGetImageInput,
		optFns ...func(*awsecr.Options),
	) (*awsecr.BatchGetImageOutput, error)
}

// ManifestClient wraps an OCI Distribution client for private Amazon ECR
// registries. It serves GetManifest through ECR's BatchGetImage API so
// manifest responses carry ECR's canonical imageId.imageDigest even when the
// Distribution HTTP endpoint omits Docker-Content-Digest, while delegating
// Ping, ListTags, GetBlob, and ListReferrers to the wrapped Distribution client.
type ManifestClient struct {
	distribution *distribution.Client
	ecr          BatchGetImageAPI
	registryID   string
}

// NewManifestClient builds a private-ECR client that fetches manifests via
// BatchGetImage and delegates all other Distribution operations to base.
func NewManifestClient(base *distribution.Client, api BatchGetImageAPI, registryID string) (*ManifestClient, error) {
	if base == nil {
		return nil, fmt.Errorf("ecr distribution client is required")
	}
	if api == nil {
		return nil, fmt.Errorf("ecr batch_get_image client is required")
	}
	return &ManifestClient{
		distribution: base,
		ecr:          api,
		registryID:   strings.TrimSpace(registryID),
	}, nil
}

// Ping delegates to the wrapped OCI Distribution client.
func (c *ManifestClient) Ping(ctx context.Context) error {
	return c.distribution.Ping(ctx)
}

// ListTags delegates to the wrapped OCI Distribution client.
func (c *ManifestClient) ListTags(ctx context.Context, repository string, limit int) (distribution.TagListResponse, error) {
	return c.distribution.ListTags(ctx, repository, limit)
}

// GetBlob delegates to the wrapped OCI Distribution client.
func (c *ManifestClient) GetBlob(ctx context.Context, repository, digest string) (distribution.BlobResponse, error) {
	return c.distribution.GetBlob(ctx, repository, digest)
}

// ListReferrers delegates to the wrapped OCI Distribution client.
func (c *ManifestClient) ListReferrers(ctx context.Context, repository, digest string) (distribution.ReferrersResponse, error) {
	return c.distribution.ListReferrers(ctx, repository, digest)
}

// GetManifest fetches a manifest or image index through ECR BatchGetImage so
// canonical imageId.imageDigest metadata is preserved alongside the manifest
// body and media type.
func (c *ManifestClient) GetManifest(ctx context.Context, repository, reference string) (distribution.ManifestResponse, error) {
	if c == nil || c.ecr == nil {
		return distribution.ManifestResponse{}, fmt.Errorf("ecr batch_get_image client is required")
	}
	trimmedRepo := strings.Trim(strings.TrimSpace(repository), "/")
	if trimmedRepo == "" {
		return distribution.ManifestResponse{}, fmt.Errorf("ecr repository name is required")
	}
	trimmedRef := strings.TrimSpace(reference)
	if trimmedRef == "" {
		return distribution.ManifestResponse{}, fmt.Errorf("ecr manifest reference is required")
	}

	var imageID ecrtypes.ImageIdentifier
	if strings.Contains(trimmedRef, ":") {
		imageID.ImageDigest = awsv2.String(trimmedRef)
	} else {
		imageID.ImageTag = awsv2.String(trimmedRef)
	}

	input := &awsecr.BatchGetImageInput{
		RepositoryName: awsv2.String(trimmedRepo),
		ImageIds:       []ecrtypes.ImageIdentifier{imageID},
		// AWS ECR's BatchGetImage accepts both OCI image indexes
		// (application/vnd.oci.image.index.v1+json) and Docker manifest lists
		// (application/vnd.docker.distribution.manifest.list.v2+json) for
		// multi-arch images, despite the legacy Smithy docstring in
		// aws-sdk-go-v2's api_op_BatchGetImage.go:46-51 listing only three
		// values. Omitting the index/list media types prevents ECR from
		// returning multi-arch indexes/lists and breaks oci_registry.image_index
		// on private ECR. Docker Schema 1 (manifest.v1+json) is intentionally
		// omitted because runtime parseManifest/mediaFamily do not emit Schema 1
		// manifests.
		AcceptedMediaTypes: []string{
			oci.MediaTypeOCIImageManifest,
			oci.MediaTypeOCIImageIndex,
			oci.MediaTypeDockerImageManifest,
			oci.MediaTypeDockerManifestList,
		},
	}
	if c.registryID != "" {
		input.RegistryId = awsv2.String(c.registryID)
	}

	out, err := c.ecr.BatchGetImage(ctx, input)
	if err != nil {
		return distribution.ManifestResponse{}, fmt.Errorf("ecr batch_get_image: %w", safeAWSError(ctx, "ecr", batchGetImageOperation, err))
	}
	if out == nil {
		return distribution.ManifestResponse{}, batchGetImageStatusError(http.StatusNotFound)
	}
	if len(out.Images) > 0 {
		img := out.Images[0]
		body := []byte(awsv2.ToString(img.ImageManifest))
		var digest string
		if img.ImageId != nil {
			digest = strings.TrimSpace(awsv2.ToString(img.ImageId.ImageDigest))
		}
		return distribution.ManifestResponse{
			Body:      body,
			Digest:    digest,
			MediaType: strings.TrimSpace(awsv2.ToString(img.ImageManifestMediaType)),
			SizeBytes: int64(len(body)),
		}, nil
	}
	if len(out.Failures) > 0 {
		return distribution.ManifestResponse{}, imageFailureError(out.Failures[0].FailureCode)
	}
	return distribution.ManifestResponse{}, batchGetImageStatusError(http.StatusNotFound)
}

func imageFailureError(code ecrtypes.ImageFailureCode) error {
	switch code {
	case ecrtypes.ImageFailureCodeImageNotFound:
		return batchGetImageStatusError(http.StatusNotFound)
	case ecrtypes.ImageFailureCodeInvalidImageTag,
		ecrtypes.ImageFailureCodeInvalidImageDigest,
		ecrtypes.ImageFailureCodeMissingDigestAndTag,
		ecrtypes.ImageFailureCodeImageTagDoesNotMatchDigest,
		ecrtypes.ImageFailureCodeImageReferencedByManifestList:
		return batchGetImageStatusError(http.StatusBadRequest)
	case ecrtypes.ImageFailureCodeKmsError,
		ecrtypes.ImageFailureCodeUpstreamAccessDenied:
		return batchGetImageStatusError(http.StatusForbidden)
	case ecrtypes.ImageFailureCodeUpstreamTooManyRequests:
		return batchGetImageStatusError(http.StatusTooManyRequests)
	case ecrtypes.ImageFailureCodeUpstreamUnavailable:
		return batchGetImageStatusError(http.StatusServiceUnavailable)
	default:
		return regfail.RegistryFailure{
			Class:   regfail.RegistryFailureTerminal,
			Message: "registry collector failed: " + regfail.RegistryFailureTerminal,
			Details: "provider=ecr operation=" + batchGetImageOperation,
			Cause: httpx.HTTPError{
				Provider:  "ecr",
				Message:   "batch_get_image failed",
				Operation: batchGetImageOperation,
			},
		}
	}
}

func batchGetImageStatusError(statusCode int) error {
	return regfail.RegistryHTTPFailure("ecr", "", batchGetImageOperation, statusCode, httpx.HTTPError{
		Provider:   "ecr",
		StatusCode: statusCode,
		Message:    http.StatusText(statusCode),
		Operation:  batchGetImageOperation,
	})
}
