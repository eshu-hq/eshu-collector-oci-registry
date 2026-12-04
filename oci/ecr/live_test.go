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

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awsecr "github.com/aws/aws-sdk-go-v2/service/ecr"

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

	credentials, err := GetDistributionCredentials(ctx, awsecr.NewFromConfig(config))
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
	if _, isPrivate := PrivateRegistryAccountID(registryHost); isPrivate {
		wrapped, err := NewManifestDigestClient(distClient)
		if err != nil {
			t.Fatalf("NewManifestDigestClient() error = %v", err)
		}
		client = wrapped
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
			indexRef,
			resp,
			[]string{oci.MediaTypeOCIImageIndex, oci.MediaTypeDockerManifestList},
		)
	}
}

func assertLiveManifestResponse(
	t *testing.T,
	reference string,
	resp distribution.ManifestResponse,
	wantMediaTypes []string,
) {
	t.Helper()

	if strings.TrimSpace(resp.Digest) == "" {
		t.Fatalf("GetManifest(%q) Digest is empty", reference)
	}
	if got := computeSHA256Digest(resp.Body); got != strings.ToLower(strings.TrimSpace(resp.Digest)) {
		t.Fatalf("GetManifest(%q) sha256(Body) = %q, want Digest %q", reference, got, resp.Digest)
	}
	if !slices.Contains(wantMediaTypes, cleanMediaType(resp.MediaType)) {
		t.Fatalf("GetManifest(%q) MediaType = %q, want one of %v", reference, resp.MediaType, wantMediaTypes)
	}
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
