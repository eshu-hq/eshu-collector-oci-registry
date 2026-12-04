// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	awsecr "github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
)

func newTestAWSECRClient(server *httptest.Server) *awsecr.Client {
	cfg := awsv2.Config{
		Region:      "us-east-1",
		Credentials: awscreds.NewStaticCredentialsProvider("test-access-key", "test-secret-key", ""),
		HTTPClient:  server.Client(),
	}
	return awsecr.NewFromConfig(cfg, func(o *awsecr.Options) {
		o.BaseEndpoint = awsv2.String(server.URL)
	})
}

func TestManifestClientRealSDKBatchGetImageWireContract(t *testing.T) {
	t.Parallel()

	const (
		accountID  = "123456789012"
		repository = "team/api"
		cfgDigest  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		amd64Dig   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		arm64Dig   = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	)

	wantAccepted := []string{
		oci.MediaTypeOCIImageManifest,
		oci.MediaTypeOCIImageIndex,
		oci.MediaTypeDockerImageManifest,
		oci.MediaTypeDockerManifestList,
	}

	ociManifest := `{"schemaVersion":2,"mediaType":"` + oci.MediaTypeOCIImageManifest + `","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"` + cfgDigest + `","size":64},"layers":[]}`
	dockerManifest := `{"schemaVersion":2,"mediaType":"` + oci.MediaTypeDockerImageManifest + `","config":{"mediaType":"application/vnd.docker.container.image.v1+json","digest":"` + cfgDigest + `","size":64},"layers":[]}`
	ociIndex := `{"schemaVersion":2,"mediaType":"` + oci.MediaTypeOCIImageIndex + `","manifests":[{"mediaType":"` + oci.MediaTypeOCIImageManifest + `","digest":"` + amd64Dig + `","size":512,"platform":{"os":"linux","architecture":"amd64"}},{"mediaType":"` + oci.MediaTypeOCIImageManifest + `","digest":"` + arm64Dig + `","size":512,"platform":{"os":"linux","architecture":"arm64"}}]}`
	dockerList := `{"schemaVersion":2,"mediaType":"` + oci.MediaTypeDockerManifestList + `","manifests":[{"mediaType":"` + oci.MediaTypeDockerImageManifest + `","digest":"` + amd64Dig + `","size":512,"platform":{"os":"linux","architecture":"amd64"}},{"mediaType":"` + oci.MediaTypeDockerImageManifest + `","digest":"` + arm64Dig + `","size":512,"platform":{"os":"linux","architecture":"arm64"}}]}`

	cases := []struct {
		name      string
		reference string
		isDigest  bool
		mediaType string
		body      string
	}{
		{
			name:      "single-arch OCI image manifest by tag",
			reference: "v1-oci",
			mediaType: oci.MediaTypeOCIImageManifest,
			body:      ociManifest,
		},
		{
			name:      "single-arch Docker image manifest by digest",
			reference: sha256Digest(dockerManifest),
			isDigest:  true,
			mediaType: oci.MediaTypeDockerImageManifest,
			body:      dockerManifest,
		},
		{
			name:      "multi-arch OCI image index by tag",
			reference: "v2-index",
			mediaType: oci.MediaTypeOCIImageIndex,
			body:      ociIndex,
		},
		{
			name:      "multi-arch Docker manifest list by digest",
			reference: sha256Digest(dockerList),
			isDigest:  true,
			mediaType: oci.MediaTypeDockerManifestList,
			body:      dockerList,
		},
	}

	base, err := NewDistributionClient(accountID+".dkr.ecr.us-east-1.amazonaws.com", "AWS", "secret", nil)
	if err != nil {
		t.Fatalf("NewDistributionClient() error = %v", err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			wantDigest := sha256Digest(tc.body)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("X-Amz-Target"); got != "AmazonEC2ContainerRegistry_V20150921.BatchGetImage" {
					t.Errorf("X-Amz-Target = %q, want BatchGetImage", got)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var wire struct {
					RegistryID         string   `json:"registryId"`
					RepositoryName     string   `json:"repositoryName"`
					AcceptedMediaTypes []string `json:"acceptedMediaTypes"`
					ImageIDs           []struct {
						ImageTag    string `json:"imageTag"`
						ImageDigest string `json:"imageDigest"`
					} `json:"imageIds"`
				}
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
					t.Errorf("decode BatchGetImage wire request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if wire.RegistryID != accountID {
					t.Errorf("wire registryId = %q, want %q", wire.RegistryID, accountID)
				}
				if wire.RepositoryName != repository {
					t.Errorf("wire repositoryName = %q, want %q", wire.RepositoryName, repository)
				}
				if !slices.Equal(wire.AcceptedMediaTypes, wantAccepted) {
					t.Errorf("wire acceptedMediaTypes = %v, want %v", wire.AcceptedMediaTypes, wantAccepted)
				}
				if len(wire.ImageIDs) != 1 {
					t.Errorf("wire imageIds len = %d, want 1", len(wire.ImageIDs))
				} else if tc.isDigest {
					if wire.ImageIDs[0].ImageDigest != tc.reference || wire.ImageIDs[0].ImageTag != "" {
						t.Errorf("wire imageIds[0] = %+v, want digest=%q", wire.ImageIDs[0], tc.reference)
					}
				} else {
					if wire.ImageIDs[0].ImageTag != tc.reference || wire.ImageIDs[0].ImageDigest != "" {
						t.Errorf("wire imageIds[0] = %+v, want tag=%q", wire.ImageIDs[0], tc.reference)
					}
				}

				imageID := map[string]any{"imageDigest": wantDigest}
				if !tc.isDigest {
					imageID["imageTag"] = tc.reference
				}
				resp, err := json.Marshal(map[string]any{
					"images": []map[string]any{{
						"imageId":                imageID,
						"imageManifest":          tc.body,
						"imageManifestMediaType": tc.mediaType,
					}},
				})
				if err != nil {
					t.Errorf("marshal BatchGetImage response: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				_, _ = w.Write(resp)
			}))
			defer server.Close()

			client, err := NewManifestClient(base, newTestAWSECRClient(server), accountID)
			if err != nil {
				t.Fatalf("NewManifestClient() error = %v", err)
			}
			got, err := client.GetManifest(context.Background(), repository, tc.reference)
			if err != nil {
				t.Fatalf("GetManifest(%q) error = %v", tc.reference, err)
			}
			if got.Digest != wantDigest {
				t.Fatalf("Digest = %q, want %q", got.Digest, wantDigest)
			}
			if sha256Digest(string(got.Body)) != got.Digest {
				t.Fatalf("sha256(Body) = %q, want %q", sha256Digest(string(got.Body)), got.Digest)
			}
			if got.MediaType != tc.mediaType {
				t.Fatalf("MediaType = %q, want %q", got.MediaType, tc.mediaType)
			}
			if string(got.Body) != tc.body || got.SizeBytes != int64(len(tc.body)) {
				t.Fatalf("Body/SizeBytes = (%d bytes, %d), want %d", len(got.Body), got.SizeBytes, len(tc.body))
			}
		})
	}
}

func TestManifestClientRealSDKBatchGetImageFailures(t *testing.T) {
	t.Parallel()

	const accountID = "123456789012"
	base, err := NewDistributionClient(accountID+".dkr.ecr.us-east-1.amazonaws.com", "AWS", "secret", nil)
	if err != nil {
		t.Fatalf("NewDistributionClient() error = %v", err)
	}

	cases := []struct {
		name       string
		code       ecrtypes.ImageFailureCode
		wantClass  string
		wantStatus int
	}{
		{
			name:       "ImageNotFound",
			code:       ecrtypes.ImageFailureCodeImageNotFound,
			wantClass:  regfail.RegistryFailureNotFound,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "UpstreamTooManyRequests",
			code:       ecrtypes.ImageFailureCodeUpstreamTooManyRequests,
			wantClass:  regfail.RegistryFailureRateLimited,
			wantStatus: http.StatusTooManyRequests,
		},
		{
			name:       "UpstreamUnavailable",
			code:       ecrtypes.ImageFailureCodeUpstreamUnavailable,
			wantClass:  regfail.RegistryFailureRetryable,
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name:       "UpstreamAccessDenied",
			code:       ecrtypes.ImageFailureCodeUpstreamAccessDenied,
			wantClass:  regfail.RegistryFailureAuthDenied,
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Amz-Target") != "AmazonEC2ContainerRegistry_V20150921.BatchGetImage" {
					t.Errorf("unexpected X-Amz-Target = %q", r.Header.Get("X-Amz-Target"))
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				body, err := json.Marshal(map[string]any{
					"failures": []map[string]any{{
						"failureCode":   string(tc.code),
						"failureReason": "secret-upstream-detail for secret-repo-" + accountID,
					}},
				})
				if err != nil {
					t.Errorf("marshal failure response: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				_, _ = w.Write(body)
			}))
			defer server.Close()

			client, err := NewManifestClient(base, newTestAWSECRClient(server), accountID)
			if err != nil {
				t.Fatalf("NewManifestClient() error = %v", err)
			}
			_, err = client.GetManifest(context.Background(), "secret-repo-"+accountID, "secret-tag")
			if err == nil {
				t.Fatal("GetManifest() error = nil, want classified failure")
			}

			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) {
				t.Fatalf("error = %T (%v), want RegistryFailure", err, err)
			}
			if regErr.FailureClass() != tc.wantClass {
				t.Fatalf("FailureClass() = %q, want %q", regErr.FailureClass(), tc.wantClass)
			}
			var httpErr httpx.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want wrapped httpx.HTTPError", err)
			}
			if httpErr.StatusCode != tc.wantStatus {
				t.Fatalf("StatusCode = %d, want %d", httpErr.StatusCode, tc.wantStatus)
			}
			if httpErr.Operation != "batch_get_image" {
				t.Fatalf("Operation = %q, want batch_get_image", httpErr.Operation)
			}
			combined := err.Error() + " " + regErr.FailureDetails()
			for _, leaked := range []string{"secret-upstream-detail", "secret-repo", "secret-tag", accountID} {
				if strings.Contains(combined, leaked) {
					t.Fatalf("error %q leaked %q", combined, leaked)
				}
			}
		})
	}
}
