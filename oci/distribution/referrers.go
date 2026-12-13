// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package distribution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
)

const (
	// maxReferrersPages bounds Link continuations followed for one subject.
	maxReferrersPages = 16
	// maxReferrersPageBytes bounds one referrers page or fallback tag index.
	maxReferrersPageBytes int64 = 4 << 20
	// maxReferrers bounds the unique referrers returned for one subject.
	maxReferrers = 1024
)

var digestPattern = regexp.MustCompile(`^([a-z0-9]+(?:[+._-][a-z0-9]+)*):([a-fA-F0-9]{32,})$`)

// ListReferrers returns descriptors attached to one subject digest. It follows
// same-origin Link rel="next" continuations up to a page and referrer bound
// and reports Truncated when it stopped early. When the registry answers the
// first Referrers API request with 404, it reads the OCI 1.0 referrers tag
// schema ("<alg>-<hex>") instead; if that tag is also absent the original 404
// is returned so callers still see an unsupported Referrers API.
func (c *Client) ListReferrers(ctx context.Context, repository, digest string) (ReferrersResponse, error) {
	endpoint := "/v2/" + repositoryPath(repository) + "/referrers/" + url.PathEscape(strings.TrimSpace(digest))
	requestURL := c.resolve(endpoint)
	headers := map[string]string{"Accept": oci.MediaTypeOCIImageIndex}
	visited := []string{requestURL.String()}
	seen := map[string]struct{}{}
	var referrers []oci.Descriptor
	for page := 0; page < maxReferrersPages; page++ {
		resp, err := c.doURL(ctx, "list_referrers", http.MethodGet, requestURL, headers)
		if err != nil {
			return ReferrersResponse{}, err
		}
		if page == 0 && resp.StatusCode == http.StatusNotFound {
			closeBody(resp.Body)
			return c.tagSchemaReferrers(ctx, repository, digest, statusError("list_referrers", resp))
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			closeBody(resp.Body)
			return ReferrersResponse{}, statusError("list_referrers", resp)
		}
		pageReferrers, err := decodeReferrerIndex(resp)
		closeBody(resp.Body)
		if err != nil {
			return ReferrersResponse{}, err
		}
		for _, referrer := range pageReferrers {
			key := strings.ToLower(strings.TrimSpace(referrer.Digest))
			if _, dup := seen[key]; dup {
				continue
			}
			if len(referrers) == maxReferrers {
				return ReferrersResponse{Referrers: referrers, Truncated: true}, nil
			}
			seen[key] = struct{}{}
			referrers = append(referrers, referrer)
		}
		reference, hasNext, validLink := nextTagListReference(resp.Header)
		if !validLink {
			return ReferrersResponse{Referrers: referrers, Truncated: true}, nil
		}
		if !hasNext {
			return ReferrersResponse{Referrers: referrers}, nil
		}
		nextURL, safe := c.safeNextURL(requestURL, endpoint, reference)
		if !safe || slices.Contains(visited, nextURL.String()) {
			return ReferrersResponse{Referrers: referrers, Truncated: true}, nil
		}
		visited = append(visited, nextURL.String())
		requestURL = nextURL
	}
	return ReferrersResponse{Referrers: referrers, Truncated: true}, nil
}

// tagSchemaReferrers reads the OCI 1.0 referrers fallback tag for digest. A
// missing tag, or a digest that has no tag-schema form, returns notFound.
func (c *Client) tagSchemaReferrers(ctx context.Context, repository, digest string, notFound error) (ReferrersResponse, error) {
	tag, ok := referrersTagSchemaReference(digest)
	if !ok {
		return ReferrersResponse{}, notFound
	}
	manifest, err := c.GetManifest(ctx, repository, tag)
	if err != nil {
		var httpErr httpx.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			return ReferrersResponse{}, notFound
		}
		return ReferrersResponse{}, err
	}
	referrers, err := parseReferrerIndex(manifest.Body)
	if err != nil {
		return ReferrersResponse{}, err
	}
	truncated := false
	if len(referrers) > maxReferrers {
		referrers = referrers[:maxReferrers]
		truncated = true
	}
	return ReferrersResponse{Referrers: referrers, Truncated: truncated, TagSchema: true}, nil
}

// referrersTagSchemaReference returns the OCI 1.0 referrers tag for a digest:
// "<alg>-<ref>" with the algorithm truncated to 32 and the encoded value to 64
// characters, lowercased.
func referrersTagSchemaReference(digest string) (string, bool) {
	match := digestPattern.FindStringSubmatch(strings.TrimSpace(digest))
	if match == nil {
		return "", false
	}
	algorithm := strings.Map(tagSafeRune, match[1])
	encoded := strings.ToLower(match[2])
	if len(algorithm) > 32 {
		algorithm = algorithm[:32]
	}
	if len(encoded) > 64 {
		encoded = encoded[:64]
	}
	return algorithm + "-" + encoded, true
}

func tagSafeRune(r rune) rune {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
		return r
	default:
		return '-'
	}
}

func decodeReferrerIndex(resp *http.Response) ([]oci.Descriptor, error) {
	body, err := readBoundedBody(resp, maxReferrersPageBytes, "referrers")
	if err != nil {
		return nil, err
	}
	return parseReferrerIndex(body)
}

func parseReferrerIndex(body []byte) ([]oci.Descriptor, error) {
	var decoded struct {
		Manifests []struct {
			MediaType    string            `json:"mediaType"`
			Digest       string            `json:"digest"`
			Size         int64             `json:"size"`
			ArtifactType string            `json:"artifactType"`
			Annotations  map[string]string `json:"annotations"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("decode OCI referrers: %w", err)
	}
	referrers := make([]oci.Descriptor, 0, len(decoded.Manifests))
	for _, manifest := range decoded.Manifests {
		referrers = append(referrers, oci.Descriptor{
			Digest:       manifest.Digest,
			MediaType:    manifest.MediaType,
			SizeBytes:    manifest.Size,
			ArtifactType: manifest.ArtifactType,
			Annotations:  manifest.Annotations,
		})
	}
	return referrers, nil
}
