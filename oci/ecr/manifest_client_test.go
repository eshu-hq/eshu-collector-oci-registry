// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	awsecr "github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/smithy-go"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
)

type fakeBatchGetImageAPI struct {
	inputs []*awsecr.BatchGetImageInput
	output *awsecr.BatchGetImageOutput
	err    error
}

func (f *fakeBatchGetImageAPI) BatchGetImage(
	_ context.Context,
	params *awsecr.BatchGetImageInput,
	_ ...func(*awsecr.Options),
) (*awsecr.BatchGetImageOutput, error) {
	f.inputs = append(f.inputs, params)
	if f.err != nil {
		return nil, f.err
	}
	return f.output, nil
}

func sha256Digest(body string) string {
	sum := sha256.Sum256([]byte(body))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestNewManifestClientValidation(t *testing.T) {
	t.Parallel()

	base, err := NewDistributionClient("123456789012.dkr.ecr.us-east-1.amazonaws.com", "AWS", "secret", nil)
	if err != nil {
		t.Fatalf("NewDistributionClient() error = %v", err)
	}
	api := &fakeBatchGetImageAPI{}

	if _, err := NewManifestClient(nil, api, "123456789012"); err == nil {
		t.Fatal("NewManifestClient(nil base) error = nil, want error")
	}
	if _, err := NewManifestClient(base, nil, "123456789012"); err == nil {
		t.Fatal("NewManifestClient(nil api) error = nil, want error")
	}

	var nilClient *ManifestClient
	if _, err := nilClient.GetManifest(context.Background(), "team/api", "latest"); err == nil {
		t.Fatal("nilClient.GetManifest() error = nil, want error")
	}
	client, err := NewManifestClient(base, api, "123456789012")
	if err != nil {
		t.Fatalf("NewManifestClient() error = %v", err)
	}
	if _, err := client.GetManifest(context.Background(), " / ", "latest"); err == nil {
		t.Fatal("blank repository GetManifest() error = nil, want error")
	}
	if _, err := client.GetManifest(context.Background(), "team/api", "  "); err == nil {
		t.Fatal("blank reference GetManifest() error = nil, want error")
	}
}

func TestManifestClientGetManifestByTagAndDigestAndDelegation(t *testing.T) {
	t.Parallel()

	const (
		configDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		manifestBody = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"` + configDigest + `","size":16},"layers":[]}`
	)
	canonicalDigest := sha256Digest(manifestBody)

	var seenPaths []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		switch r.URL.Path {
		case "/v2/":
			w.WriteHeader(http.StatusOK)
		case "/v2/team/api/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"team/api","tags":["v1.0.0"]}`))
		case "/v2/team/api/blobs/" + configDigest:
			w.Header().Set("Content-Type", "application/vnd.oci.image.config.v1+json")
			_, _ = w.Write([]byte(`{"config":{}}`))
		case "/v2/team/api/referrers/" + canonicalDigest:
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
			_, _ = w.Write([]byte(`{"manifests":[]}`))
		default:
			t.Errorf("unexpected Distribution HTTP path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	base, err := NewDistributionClient(server.URL, "AWS", "test-pass", server.Client())
	if err != nil {
		t.Fatalf("NewDistributionClient() error = %v", err)
	}
	api := &fakeBatchGetImageAPI{
		output: &awsecr.BatchGetImageOutput{
			Images: []ecrtypes.Image{
				{
					ImageId: &ecrtypes.ImageIdentifier{
						ImageDigest: awsv2.String(canonicalDigest),
						ImageTag:    awsv2.String("v1.0.0"),
					},
					ImageManifest:          awsv2.String(manifestBody),
					ImageManifestMediaType: awsv2.String(oci.MediaTypeOCIImageManifest),
				},
			},
		},
	}

	client, err := NewManifestClient(base, api, " 123456789012 ")
	if err != nil {
		t.Fatalf("NewManifestClient() error = %v", err)
	}

	// Tag fetch via BatchGetImage.
	tagResp, err := client.GetManifest(context.Background(), " /team/api/ ", " v1.0.0 ")
	if err != nil {
		t.Fatalf("GetManifest(tag) error = %v", err)
	}
	if tagResp.Digest != canonicalDigest {
		t.Fatalf("Digest = %q, want %q", tagResp.Digest, canonicalDigest)
	}
	if got := sha256Digest(string(tagResp.Body)); got != tagResp.Digest {
		t.Fatalf("sha256(Body) = %q, want canonical Digest %q", got, tagResp.Digest)
	}
	if tagResp.MediaType != oci.MediaTypeOCIImageManifest {
		t.Fatalf("MediaType = %q, want %q", tagResp.MediaType, oci.MediaTypeOCIImageManifest)
	}
	if tagResp.SizeBytes != int64(len(manifestBody)) {
		t.Fatalf("SizeBytes = %d, want %d", tagResp.SizeBytes, len(manifestBody))
	}

	if len(api.inputs) != 1 {
		t.Fatalf("BatchGetImage calls = %d, want 1", len(api.inputs))
	}
	tagInput := api.inputs[0]
	if got := awsv2.ToString(tagInput.RegistryId); got != "123456789012" {
		t.Fatalf("RegistryId = %q, want 123456789012", got)
	}
	if got := awsv2.ToString(tagInput.RepositoryName); got != "team/api" {
		t.Fatalf("RepositoryName = %q, want team/api", got)
	}
	if len(tagInput.ImageIds) != 1 || awsv2.ToString(tagInput.ImageIds[0].ImageTag) != "v1.0.0" || tagInput.ImageIds[0].ImageDigest != nil {
		t.Fatalf("tag ImageIds = %+v, want single ImageTag=v1.0.0", tagInput.ImageIds)
	}
	wantMediaTypes := []string{
		oci.MediaTypeOCIImageManifest,
		oci.MediaTypeOCIImageIndex,
		oci.MediaTypeDockerImageManifest,
		oci.MediaTypeDockerManifestList,
	}
	if !slices.Equal(tagInput.AcceptedMediaTypes, wantMediaTypes) {
		t.Fatalf("AcceptedMediaTypes = %v, want %v", tagInput.AcceptedMediaTypes, wantMediaTypes)
	}

	// Digest fetch via BatchGetImage (also checks blank registryID omits RegistryId).
	noRegClient, err := NewManifestClient(base, api, "")
	if err != nil {
		t.Fatalf("NewManifestClient(empty registryID) error = %v", err)
	}
	digestResp, err := noRegClient.GetManifest(context.Background(), "team/api", canonicalDigest)
	if err != nil {
		t.Fatalf("GetManifest(digest) error = %v", err)
	}
	if digestResp.Digest != canonicalDigest {
		t.Fatalf("digest fetch Digest = %q, want %q", digestResp.Digest, canonicalDigest)
	}
	digestInput := api.inputs[1]
	if digestInput.RegistryId != nil {
		t.Fatalf("RegistryId = %q, want nil when unset", awsv2.ToString(digestInput.RegistryId))
	}
	if len(digestInput.ImageIds) != 1 || awsv2.ToString(digestInput.ImageIds[0].ImageDigest) != canonicalDigest || digestInput.ImageIds[0].ImageTag != nil {
		t.Fatalf("digest ImageIds = %+v, want single ImageDigest=%q", digestInput.ImageIds, canonicalDigest)
	}

	// Verify Ping, ListTags, GetBlob, ListReferrers delegate to Distribution client.
	if err := client.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	tags, err := client.ListTags(context.Background(), "team/api", 10)
	if err != nil || !slices.Equal(tags.Tags, []string{"v1.0.0"}) {
		t.Fatalf("ListTags() = (%+v, %v), want [v1.0.0]", tags, err)
	}
	blob, err := client.GetBlob(context.Background(), "team/api", configDigest)
	if err != nil || string(blob.Body) != `{"config":{}}` {
		t.Fatalf("GetBlob() = (%+v, %v)", blob, err)
	}
	referrers, err := client.ListReferrers(context.Background(), "team/api", canonicalDigest)
	if err != nil || len(referrers.Referrers) != 0 {
		t.Fatalf("ListReferrers() = (%+v, %v)", referrers, err)
	}
	wantPaths := []string{
		"/v2/",
		"/v2/team/api/tags/list",
		"/v2/team/api/blobs/" + configDigest,
		"/v2/team/api/referrers/" + canonicalDigest,
	}
	if !slices.Equal(seenPaths, wantPaths) {
		t.Fatalf("delegated HTTP paths = %v, want %v", seenPaths, wantPaths)
	}
}

func TestManifestClientBlankImageDigestPreservesComputedFallback(t *testing.T) {
	t.Parallel()

	base, err := NewDistributionClient("123456789012.dkr.ecr.us-east-1.amazonaws.com", "AWS", "secret", nil)
	if err != nil {
		t.Fatalf("NewDistributionClient() error = %v", err)
	}

	cases := []struct {
		name    string
		imageID *ecrtypes.ImageIdentifier
	}{
		{name: "nil imageId", imageID: nil},
		{name: "blank imageDigest", imageID: &ecrtypes.ImageIdentifier{ImageDigest: awsv2.String("   ")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			body := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`
			api := &fakeBatchGetImageAPI{
				output: &awsecr.BatchGetImageOutput{
					Images: []ecrtypes.Image{{
						ImageId:                tc.imageID,
						ImageManifest:          awsv2.String(body),
						ImageManifestMediaType: awsv2.String(oci.MediaTypeOCIImageManifest),
					}},
				},
			}
			client, err := NewManifestClient(base, api, "123456789012")
			if err != nil {
				t.Fatalf("NewManifestClient() error = %v", err)
			}
			resp, err := client.GetManifest(context.Background(), "team/api", "latest")
			if err != nil {
				t.Fatalf("GetManifest() error = %v", err)
			}
			if resp.Digest != "" {
				t.Fatalf("Digest = %q, want empty string so runtime computes fallback and warns", resp.Digest)
			}
			if string(resp.Body) != body || resp.SizeBytes != int64(len(body)) {
				t.Fatalf("Body/SizeBytes = (%q, %d), want (%q, %d)", string(resp.Body), resp.SizeBytes, body, len(body))
			}
		})
	}
}

func failureOutput(code ecrtypes.ImageFailureCode, reason string) *awsecr.BatchGetImageOutput {
	return &awsecr.BatchGetImageOutput{
		Failures: []ecrtypes.ImageFailure{{
			FailureCode:   code,
			FailureReason: awsv2.String(reason),
		}},
	}
}

func TestManifestClientFailureMappingsAndRedaction(t *testing.T) {
	t.Parallel()

	base, err := NewDistributionClient("123456789012.dkr.ecr.us-east-1.amazonaws.com", "AWS", "secret", nil)
	if err != nil {
		t.Fatalf("NewDistributionClient() error = %v", err)
	}

	cases := []struct {
		name       string
		output     *awsecr.BatchGetImageOutput
		wantClass  string
		wantStatus int
	}{
		{
			name:       "ImageNotFound",
			output:     failureOutput(ecrtypes.ImageFailureCodeImageNotFound, "Requested image not found in secret-repo-123456789012 tag secret-tag"),
			wantClass:  regfail.RegistryFailureNotFound,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "InvalidImageTag",
			output:     failureOutput(ecrtypes.ImageFailureCodeInvalidImageTag, "secret-tag invalid in secret-repo-123456789012"),
			wantClass:  regfail.RegistryFailureTerminal,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "InvalidImageDigest",
			output:     failureOutput(ecrtypes.ImageFailureCodeInvalidImageDigest, "bad digest secret-digest"),
			wantClass:  regfail.RegistryFailureTerminal,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "MissingDigestAndTag",
			output:     failureOutput(ecrtypes.ImageFailureCodeMissingDigestAndTag, "missing in secret-repo-123456789012"),
			wantClass:  regfail.RegistryFailureTerminal,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "ImageTagDoesNotMatchDigest",
			output:     failureOutput(ecrtypes.ImageFailureCodeImageTagDoesNotMatchDigest, "mismatch secret-digest"),
			wantClass:  regfail.RegistryFailureTerminal,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "ImageReferencedByManifestList",
			output:     failureOutput(ecrtypes.ImageFailureCodeImageReferencedByManifestList, "referenced secret-digest"),
			wantClass:  regfail.RegistryFailureTerminal,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "KmsError",
			output:     failureOutput(ecrtypes.ImageFailureCodeKmsError, "arn:aws:kms:us-east-1:123456789012:key/secret-key denied"),
			wantClass:  regfail.RegistryFailureAuthDenied,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "default unknown failure code",
			output:     failureOutput(ecrtypes.ImageFailureCodeImageInaccessible, "inaccessible secret-repo-123456789012"),
			wantClass:  regfail.RegistryFailureTerminal,
			wantStatus: 0,
		},
		{
			name:       "empty images and empty failures",
			output:     &awsecr.BatchGetImageOutput{},
			wantClass:  regfail.RegistryFailureNotFound,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "nil output",
			output:     nil,
			wantClass:  regfail.RegistryFailureNotFound,
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, err := NewManifestClient(base, &fakeBatchGetImageAPI{output: tc.output}, "123456789012")
			if err != nil {
				t.Fatalf("NewManifestClient() error = %v", err)
			}
			_, err = client.GetManifest(context.Background(), "secret-repo-123456789012", "secret-tag")
			if err == nil {
				t.Fatal("GetManifest() error = nil, want failure")
			}

			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) {
				t.Fatalf("error = %T (%v), want RegistryFailure", err, err)
			}
			if regErr.FailureClass() != tc.wantClass {
				t.Fatalf("FailureClass() = %q, want %q", regErr.FailureClass(), tc.wantClass)
			}
			if !strings.Contains(regErr.FailureDetails(), "operation=batch_get_image") {
				t.Fatalf("FailureDetails() = %q, want operation=batch_get_image", regErr.FailureDetails())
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
			for _, leaked := range []string{"secret-repo", "secret-tag", "secret-digest", "secret-key", "123456789012"} {
				if strings.Contains(combined, leaked) {
					t.Fatalf("error %q leaked %q", combined, leaked)
				}
			}
		})
	}
}

func TestManifestClientAWSErrorClassificationAndRedaction(t *testing.T) {
	t.Parallel()

	base, err := NewDistributionClient("123456789012.dkr.ecr.us-east-1.amazonaws.com", "AWS", "secret", nil)
	if err != nil {
		t.Fatalf("NewDistributionClient() error = %v", err)
	}

	cases := []struct {
		name      string
		err       error
		wantClass string
	}{
		{
			name: "access denied",
			err: &smithy.GenericAPIError{
				Code:    "AccessDeniedException",
				Message: "User arn:aws:iam::123456789012:role/secret-role is not authorized",
				Fault:   smithy.FaultClient,
			},
			wantClass: regfail.RegistryFailureAuthDenied,
		},
		{
			name: "repository not found",
			err: &smithy.GenericAPIError{
				Code:    "RepositoryNotFoundException",
				Message: "The repository secret-repo in account 123456789012 does not exist",
				Fault:   smithy.FaultClient,
			},
			wantClass: regfail.RegistryFailureNotFound,
		},
		{
			name: "throttled",
			err: &smithy.GenericAPIError{
				Code:    "ThrottlingException",
				Message: "rate exceeded for 123456789012",
				Fault:   smithy.FaultClient,
			},
			wantClass: regfail.RegistryFailureRateLimited,
		},
		{
			name:      "transient transport",
			err:       io.ErrUnexpectedEOF,
			wantClass: regfail.RegistryFailureRetryable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, err := NewManifestClient(base, &fakeBatchGetImageAPI{err: tc.err}, "123456789012")
			if err != nil {
				t.Fatalf("NewManifestClient() error = %v", err)
			}
			_, err = client.GetManifest(context.Background(), "secret-repo", "v1")
			if err == nil {
				t.Fatal("GetManifest() error = nil, want classified AWS failure")
			}
			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) {
				t.Fatalf("error = %T (%v), want RegistryFailure", err, err)
			}
			if regErr.FailureClass() != tc.wantClass {
				t.Fatalf("FailureClass() = %q, want %q", regErr.FailureClass(), tc.wantClass)
			}
			if !strings.Contains(regErr.FailureDetails(), "operation=batch_get_image") {
				t.Fatalf("FailureDetails() = %q, want operation=batch_get_image", regErr.FailureDetails())
			}
			for _, leaked := range []string{"secret-role", "secret-repo", "123456789012"} {
				if strings.Contains(err.Error(), leaked) {
					t.Fatalf("error %q leaked %q", err.Error(), leaked)
				}
			}
		})
	}

	// Context cancellation passes through unchanged.
	client, err := NewManifestClient(base, &fakeBatchGetImageAPI{err: context.Canceled}, "123456789012")
	if err != nil {
		t.Fatalf("NewManifestClient() error = %v", err)
	}
	if _, err := client.GetManifest(context.Background(), "team/api", "v1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetManifest(canceled) error = %v, want context.Canceled", err)
	}
}
