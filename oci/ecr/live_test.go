// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awsecr "github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

type liveRegistryClient interface {
	Ping(context.Context) error
	ListTags(context.Context, string, int) (distribution.TagListResponse, error)
	GetManifest(context.Context, string, string) (distribution.ManifestResponse, error)
}

func TestLiveECRDistributionTags(t *testing.T) {
	if os.Getenv("ESHU_ECR_OCI_LIVE") != "1" {
		t.Skip("set ESHU_ECR_OCI_LIVE=1 to run the live ECR OCI smoke")
	}
	region := firstEnv("ESHU_ECR_OCI_REGION", "AWS_REGION", "AWS_DEFAULT_REGION")
	repository := os.Getenv("ESHU_ECR_OCI_REPOSITORY")
	if region == "" || repository == "" {
		t.Skip("set ESHU_ECR_OCI_REGION and ESHU_ECR_OCI_REPOSITORY for tag listing")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	options := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(region)}
	if profile := firstEnv("ESHU_ECR_AWS_PROFILE", "AWS_PROFILE"); profile != "" {
		options = append(options, awsconfig.WithSharedConfigProfile(profile))
	}
	config, err := awsconfig.LoadDefaultConfig(ctx, options...)
	if err != nil {
		t.Fatalf("load AWS configuration: %v", err)
	}

	ecrClient := awsecr.NewFromConfig(config)
	credentials, err := GetDistributionCredentials(ctx, ecrClient)
	if err != nil {
		t.Fatalf("GetDistributionCredentials() error = %v", err)
	}
	registryHost, err := liveRegistryHost(region, credentials.ProxyEndpoint)
	if err != nil {
		t.Fatalf("liveRegistryHost() error = %v", err)
	}
	distClient, err := NewDistributionClient(
		registryHost,
		credentials.Username,
		credentials.Password,
		&http.Client{Timeout: 20 * time.Second},
	)
	if err != nil {
		t.Fatalf("NewDistributionClient() error = %v", err)
	}

	var client liveRegistryClient = distClient
	registryID, isPrivate := livePrivateRegistryID(registryHost)
	if isPrivate {
		manifestClient, err := NewManifestClient(distClient, ecrClient, registryID)
		if err != nil {
			t.Fatalf("NewManifestClient() error = %v", err)
		}
		client = manifestClient
	}

	if err := client.Ping(ctx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if _, err := client.ListTags(ctx, repository, 100); err != nil {
		t.Fatalf("ListTags() error = %v", err)
	}
	if reference := strings.TrimSpace(os.Getenv("ESHU_ECR_OCI_REFERENCE")); reference != "" {
		resp, err := client.GetManifest(ctx, repository, reference)
		if err != nil {
			t.Fatalf("GetManifest(%q) error = %v", reference, err)
		}
		assertLiveManifestResponse(
			t,
			ctx,
			ecrClient,
			registryID,
			isPrivate,
			repository,
			reference,
			resp,
			[]string{oci.MediaTypeOCIImageManifest, oci.MediaTypeDockerImageManifest},
		)
	}
	if indexRef := strings.TrimSpace(os.Getenv("ESHU_ECR_OCI_INDEX_REFERENCE")); indexRef != "" {
		resp, err := client.GetManifest(ctx, repository, indexRef)
		if err != nil {
			t.Fatalf("GetManifest(index %q) error = %v", indexRef, err)
		}
		assertLiveManifestResponse(
			t,
			ctx,
			ecrClient,
			registryID,
			isPrivate,
			repository,
			indexRef,
			resp,
			[]string{oci.MediaTypeOCIImageIndex, oci.MediaTypeDockerManifestList},
		)
	}
}

func assertLiveManifestResponse(
	t *testing.T,
	ctx context.Context,
	ecrClient *awsecr.Client,
	registryID string,
	isPrivate bool,
	repository string,
	reference string,
	resp distribution.ManifestResponse,
	wantMediaTypes []string,
) {
	t.Helper()

	if strings.TrimSpace(resp.Digest) == "" {
		t.Fatalf("GetManifest(%q) Digest is empty", reference)
	}
	if got := sha256Digest(string(resp.Body)); got != resp.Digest {
		t.Fatalf("GetManifest(%q) sha256(Body) = %q, want Digest %q", reference, got, resp.Digest)
	}
	if !slices.Contains(wantMediaTypes, resp.MediaType) {
		t.Fatalf("GetManifest(%q) MediaType = %q, want one of %v", reference, resp.MediaType, wantMediaTypes)
	}
	if !isPrivate {
		return
	}

	var imageID ecrtypes.ImageIdentifier
	if strings.Contains(reference, ":") {
		imageID.ImageDigest = awsv2.String(reference)
	} else {
		imageID.ImageTag = awsv2.String(reference)
	}
	input := &awsecr.BatchGetImageInput{
		RepositoryName: awsv2.String(strings.Trim(strings.TrimSpace(repository), "/")),
		ImageIds:       []ecrtypes.ImageIdentifier{imageID},
		AcceptedMediaTypes: []string{
			oci.MediaTypeOCIImageManifest,
			oci.MediaTypeOCIImageIndex,
			oci.MediaTypeDockerImageManifest,
			oci.MediaTypeDockerManifestList,
		},
	}
	if registryID != "" {
		input.RegistryId = awsv2.String(registryID)
	}
	out, err := ecrClient.BatchGetImage(ctx, input)
	if err != nil {
		t.Fatalf("BatchGetImage(%q) error = %v", reference, err)
	}
	if len(out.Images) == 0 || out.Images[0].ImageId == nil {
		t.Fatalf("BatchGetImage(%q) returned no imageId", reference)
	}
	wantDigest := strings.TrimSpace(awsv2.ToString(out.Images[0].ImageId.ImageDigest))
	if resp.Digest != wantDigest {
		t.Fatalf("GetManifest(%q) Digest = %q, want BatchGetImage imageId.imageDigest %q", reference, resp.Digest, wantDigest)
	}
}

func livePrivateRegistryID(registryHost string) (string, bool) {
	if id, ok := PrivateRegistryAccountID(registryHost); ok {
		return id, true
	}
	if id := strings.TrimSpace(os.Getenv("ESHU_ECR_OCI_REGISTRY_ID")); id != "" {
		return id, true
	}
	return "", false
}

func registryHostFromEndpoint(endpoint string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return "", err
	}
	return parsed.Host, nil
}

func liveRegistryHost(region, proxyEndpoint string) (string, error) {
	if registryHost := os.Getenv("ESHU_ECR_OCI_REGISTRY_HOST"); registryHost != "" {
		return registryHost, nil
	}
	if registryID := os.Getenv("ESHU_ECR_OCI_REGISTRY_ID"); registryID != "" {
		return PrivateRegistryHost(registryID, region)
	}
	return registryHostFromEndpoint(proxyEndpoint)
}

func firstEnv(keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	return ""
}
