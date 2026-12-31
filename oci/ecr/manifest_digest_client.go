// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
	"github.com/eshu-hq/eshu-sdk/collector/transport"
)

const mediaTypeOCIArtifactManifest = "application/vnd.oci.artifact.manifest.v1+json"

var sha256RefPattern = regexp.MustCompile(`^sha256:[a-fA-F0-9]{64}$`)

// ManifestDigestClient wraps an OCI Distribution client for private Amazon ECR
// registries. It delegates Distribution manifest/blob/referrer calls to the
// underlying client, canonicalizes content-addressed SHA-256 manifest and index
// digests locally when private ECR omits the Docker-Content-Digest response
// header while verifying digest integrity fail-closed, and — when wired with an
// ECR DescribeImagesAPI — orders repository tags by ImagePushedAt descending so
// bounded tag limits prioritize recently pushed images instead of arbitrary
// lexicographical /v2/<repo>/tags/list truncation.
type ManifestDigestClient struct {
	base           *distribution.Client
	describeImages DescribeImagesAPI
	registryID     string
}

// NewManifestDigestClient builds a private-ECR wrapper around base that
// delegates all OCI Distribution calls and canonicalizes content-addressed
// manifest digests when Docker-Content-Digest is absent.
func NewManifestDigestClient(base *distribution.Client) (*ManifestDigestClient, error) {
	if base == nil {
		return nil, fmt.Errorf("ecr distribution client is required")
	}
	return &ManifestDigestClient{base: base}, nil
}

// WithDescribeImages configures private ECR recency-ordered tag listing via
// DescribeImages. When client is nil, ListTags falls back to the underlying OCI
// Distribution /v2/<repo>/tags/list client.
func (c *ManifestDigestClient) WithDescribeImages(client DescribeImagesAPI, registryID string) *ManifestDigestClient {
	if c == nil {
		return nil
	}
	c.describeImages = client
	c.registryID = strings.TrimSpace(registryID)
	return c
}

// Ping delegates to the underlying OCI Distribution client.
func (c *ManifestDigestClient) Ping(ctx context.Context) error {
	if c == nil || c.base == nil {
		return fmt.Errorf("ecr manifest digest client is not initialized")
	}
	return c.base.Ping(ctx)
}

// ListTags returns up to limit unique tags for repository. It queries the
// bounded OCI Distribution /v2/<repo>/tags/list?n=limit+1 endpoint first so
// small repositories (Complete=true) incur zero ECR control-plane calls. Only
// when the repository exceeds limit (Complete=false) and a DescribeImagesAPI is
// configured does it escalate to ECR DescribeImages ordered by ImagePushedAt
// descending so recent deployments survive tight tag limits. If
// ecr:DescribeImages is denied by a least-privilege IAM policy, it falls back
// to the bounded Distribution tag list with FallbackReason set so the runtime
// records a visible tag_list_truncated warning rather than failing the claim.
func (c *ManifestDigestClient) ListTags(ctx context.Context, repository string, limit int) (distribution.TagListResponse, error) {
	if c == nil || c.base == nil {
		return distribution.TagListResponse{}, fmt.Errorf("ecr manifest digest client is not initialized")
	}
	resp, err := c.base.ListTags(ctx, repository, limit)
	if err != nil {
		return distribution.TagListResponse{}, err
	}
	if resp.Complete || c.describeImages == nil {
		return resp, nil
	}
	recent, err := ListRecentTags(ctx, c.describeImages, c.registryID, repository, limit)
	if err != nil {
		var failure regfail.RegistryFailure
		if errors.As(err, &failure) && failure.Class == regfail.RegistryFailureAuthDenied {
			resp.FallbackReason = "ecr:DescribeImages access denied; fell back to lexicographic distribution tag list"
			return resp, nil
		}
		return distribution.TagListResponse{}, err
	}
	return recent, nil
}

// GetBlob delegates to the underlying OCI Distribution client.
func (c *ManifestDigestClient) GetBlob(ctx context.Context, repository, digest string) (distribution.BlobResponse, error) {
	if c == nil || c.base == nil {
		return distribution.BlobResponse{}, fmt.Errorf("ecr manifest digest client is not initialized")
	}
	return c.base.GetBlob(ctx, repository, digest)
}

// ListReferrers delegates to the underlying OCI Distribution client.
func (c *ManifestDigestClient) ListReferrers(ctx context.Context, repository, digest string) (distribution.ReferrersResponse, error) {
	if c == nil || c.base == nil {
		return distribution.ReferrersResponse{}, fmt.Errorf("ecr manifest digest client is not initialized")
	}
	return c.base.ListReferrers(ctx, repository, digest)
}

// GetManifest fetches a manifest or image index through the underlying OCI
// Distribution client, enforces fail-closed digest integrity checks, populates
// resp.Digest from sha256(resp.Body) when private ECR omits
// Docker-Content-Digest for a valid JSON object carrying a content-addressed
// OCI or Docker Schema 2 media type, and promotes empty or generic
// application/json Content-Type headers to that resolved media type so
// downstream manifest/index classification stays consistent.
func (c *ManifestDigestClient) GetManifest(ctx context.Context, repository, reference string) (distribution.ManifestResponse, error) {
	if c == nil || c.base == nil {
		return distribution.ManifestResponse{}, fmt.Errorf("ecr manifest digest client is not initialized")
	}
	resp, err := c.base.GetManifest(ctx, repository, reference)
	if err != nil {
		return distribution.ManifestResponse{}, err
	}

	var computedDigest string
	if len(resp.Body) > 0 {
		computedDigest = computeSHA256Digest(resp.Body)
	}
	bodyMediaType, validJSONObject := parseManifestObjectMediaType(resp.Body)
	resolvedMediaType := resolveManifestMediaType(resp.MediaType, bodyMediaType)

	trimmedRef := strings.TrimSpace(reference)
	if sha256RefPattern.MatchString(trimmedRef) {
		if len(resp.Body) == 0 || computedDigest != strings.ToLower(trimmedRef) {
			return distribution.ManifestResponse{}, manifestDigestIntegrityError("ecr manifest body does not match requested sha256 reference")
		}
	}

	if headerDigest := strings.TrimSpace(resp.Digest); headerDigest != "" {
		if len(resp.Body) > 0 && isContentAddressedMediaType(resolvedMediaType) && strings.ToLower(headerDigest) != computedDigest {
			return distribution.ManifestResponse{}, manifestDigestIntegrityError("ecr manifest header digest conflicts with response body")
		}
		if len(resp.Body) > 0 && validJSONObject && isGenericManifestMediaType(resp.MediaType) && isContentAddressedMediaType(resolvedMediaType) {
			resp.MediaType = resolvedMediaType
		}
		return resp, nil
	}

	if len(resp.Body) > 0 && validJSONObject && isContentAddressedMediaType(resolvedMediaType) {
		resp.Digest = computedDigest
		if isGenericManifestMediaType(resp.MediaType) {
			resp.MediaType = resolvedMediaType
		}
	}
	return resp, nil
}

func computeSHA256Digest(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func parseManifestObjectMediaType(body []byte) (string, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", false
	}
	var raw struct {
		MediaType string `json:"mediaType"`
	}
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return "", false
	}
	return strings.TrimSpace(raw.MediaType), true
}

func cleanMediaType(raw string) string {
	before, _, _ := strings.Cut(strings.TrimSpace(raw), ";")
	return strings.ToLower(strings.TrimSpace(before))
}

func isGenericManifestMediaType(raw string) bool {
	mt := cleanMediaType(raw)
	return mt == "" || mt == "application/json"
}

func resolveManifestMediaType(headerMediaType, bodyMediaType string) string {
	if !isGenericManifestMediaType(headerMediaType) {
		return cleanMediaType(headerMediaType)
	}
	return cleanMediaType(bodyMediaType)
}

func isContentAddressedMediaType(mediaType string) bool {
	switch cleanMediaType(mediaType) {
	case oci.MediaTypeOCIImageManifest,
		oci.MediaTypeOCIImageIndex,
		oci.MediaTypeDockerImageManifest,
		oci.MediaTypeDockerManifestList,
		mediaTypeOCIArtifactManifest:
		return true
	default:
		return false
	}
}

func manifestDigestIntegrityError(message string) error {
	return regfail.RegistryFailure{
		Class:   regfail.RegistryFailureTerminal,
		Message: message,
		Details: "provider=ecr operation=get_manifest",
		Cause: transport.HTTPError{
			Provider:  "ecr",
			Operation: "get_manifest",
			Message:   message,
			Cause:     distribution.ErrDigestIntegrity,
		},
	}
}
