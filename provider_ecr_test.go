// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
)

func fakeSTS(t *testing.T, status int, body string, onRequest func(*http.Request)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onRequest != nil {
			onRequest(r)
		}
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func stsAssumeRoleSuccessXML(expiration time.Time) string {
	return `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleResult>
    <Credentials>
      <AccessKeyId>ASIATESTASSUMEDKEY</AccessKeyId>
      <SecretAccessKey>test-assumed-secret</SecretAccessKey>
      <SessionToken>test-assumed-session-token</SessionToken>
      <Expiration>` + expiration.UTC().Format(time.RFC3339) + `</Expiration>
    </Credentials>
  </AssumeRoleResult>
</AssumeRoleResponse>`
}

func stsAccessDeniedXML() string {
	return `<ErrorResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <Error>
    <Type>Sender</Type>
    <Code>AccessDenied</Code>
    <Message>User is not authorized to perform sts:AssumeRole with external-id-secret</Message>
  </Error>
</ErrorResponse>`
}

func TestProviderFactoryDiscoverRepositoriesECRReusesAssumeRoleAndAuthTokenOnce(t *testing.T) {
	var stsCalls atomic.Int32
	var describeCalls atomic.Int32
	var authTokenCalls atomic.Int32

	stsServer := fakeSTS(t, http.StatusOK, stsAssumeRoleSuccessXML(time.Now().Add(time.Hour)), func(r *http.Request) {
		stsCalls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm() error = %v", err)
			return
		}
		if got := r.Form.Get("Action"); got != "AssumeRole" {
			t.Errorf("STS Action = %q, want AssumeRole", got)
		}
		if got := r.Form.Get("RoleArn"); got != "arn:aws:iam::123456789012:role/eshu-ecr-read" {
			t.Errorf("RoleArn = %q", got)
		}
		if got := r.Form.Get("ExternalId"); got != "external-id-secret" {
			t.Errorf("ExternalId = %q", got)
		}
		if got := r.Form.Get("RoleSessionName"); got != "eshu-collector-oci-registry-read" {
			t.Errorf("RoleSessionName = %q", got)
		}
	})

	ecrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		switch r.Header.Get("X-Amz-Target") {
		case "AmazonEC2ContainerRegistry_V20150921.DescribeRepositories":
			call := describeCalls.Add(1)
			if call == 1 {
				_, _ = w.Write([]byte(`{"repositories":[{"repositoryName":"team/z-svc"}],"nextToken":"page-2"}`))
				return
			}
			_, _ = w.Write([]byte(`{"repositories":[{"repositoryName":"team/a-svc"}]}`))
		case "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken":
			authTokenCalls.Add(1)
			_, _ = w.Write([]byte(ecrSuccessBody(t)))
		default:
			t.Errorf("unexpected X-Amz-Target = %q", r.Header.Get("X-Amz-Target"))
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(ecrServer.Close)

	pinAWSEnv(t, ecrServer.URL)
	t.Setenv("AWS_ENDPOINT_URL_STS", stsServer.URL)

	target := runtime.TargetConfig{
		Provider:             oci.ProviderECR,
		Registry:             "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		RegistryHost:         "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		RegistryID:           "123456789012",
		Region:               "us-east-1",
		RepositoryLimit:      100,
		DiscoverRepositories: true,
		AssumeRole: &runtime.AssumeRoleConfig{
			Mode:       runtime.AssumeRoleModeCentral,
			RoleARN:    "arn:aws:iam::123456789012:role/eshu-ecr-read",
			ExternalID: "external-id-secret",
		},
	}

	discovery, err := providerFactory{}.DiscoverRepositories(context.Background(), target)
	if err != nil {
		t.Fatalf("DiscoverRepositories() error = %v", err)
	}
	if discovery.Truncated {
		t.Fatal("Truncated = true, want false")
	}
	if want := []string{"team/a-svc", "team/z-svc"}; !slices.Equal(discovery.Repositories, want) {
		t.Fatalf("Repositories = %v, want %v", discovery.Repositories, want)
	}
	if discovery.Client == nil {
		t.Fatal("Client = nil, want shared ECR Distribution client")
	}
	if stsCalls.Load() != 1 {
		t.Fatalf("STS AssumeRole calls = %d, want 1", stsCalls.Load())
	}
	if describeCalls.Load() != 2 {
		t.Fatalf("ECR DescribeRepositories calls = %d, want 2", describeCalls.Load())
	}
	if authTokenCalls.Load() != 1 {
		t.Fatalf("ECR GetAuthorizationToken calls = %d, want 1", authTokenCalls.Load())
	}
}

func TestProviderFactoryDiscoverRepositoriesECREmptySkipsAuthToken(t *testing.T) {
	var authTokenCalls atomic.Int32
	ecrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		if r.Header.Get("X-Amz-Target") == "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken" {
			authTokenCalls.Add(1)
		}
		_, _ = w.Write([]byte(`{"repositories":[]}`))
	}))
	t.Cleanup(ecrServer.Close)
	pinAWSEnv(t, ecrServer.URL)

	discovery, err := providerFactory{}.DiscoverRepositories(context.Background(), runtime.TargetConfig{
		Provider:             oci.ProviderECR,
		Registry:             "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		RegistryID:           "123456789012",
		Region:               "us-east-1",
		RepositoryLimit:      100,
		DiscoverRepositories: true,
	})
	if err != nil {
		t.Fatalf("DiscoverRepositories() error = %v", err)
	}
	if len(discovery.Repositories) != 0 || discovery.Client != nil {
		t.Fatalf("discovery = %+v, want empty repos and nil client", discovery)
	}
	if authTokenCalls.Load() != 0 {
		t.Fatalf("GetAuthorizationToken calls = %d, want 0 for empty account", authTokenCalls.Load())
	}
}

func TestProviderFactoryAssumeRoleDeniedFailsImmediatelyAndSafely(t *testing.T) {
	stsServer := fakeSTS(t, http.StatusForbidden, stsAccessDeniedXML(), nil)
	ecrServer := fakeECR(t, http.StatusOK, ecrSuccessBody(t))
	pinAWSEnv(t, ecrServer.URL)
	t.Setenv("AWS_ENDPOINT_URL_STS", stsServer.URL)

	target := runtime.TargetConfig{
		Provider:        oci.ProviderECR,
		Registry:        "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		RegistryHost:    "123456789012.dkr.ecr.us-east-1.amazonaws.com",
		RegistryID:      "123456789012",
		Region:          "us-east-1",
		RepositoryLimit: 100,
		AssumeRole: &runtime.AssumeRoleConfig{
			Mode:       runtime.AssumeRoleModeCentral,
			RoleARN:    "arn:aws:iam::123456789012:role/eshu-ecr-read",
			ExternalID: "external-id-secret",
		},
	}

	_, err := providerFactory{}.DiscoverRepositories(context.Background(), target)
	if err == nil {
		t.Fatal("DiscoverRepositories() error = nil, want STS denial")
	}
	var regErr regfail.RegistryFailure
	if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureAuthDenied {
		t.Fatalf("error = %v, want RegistryFailureAuthDenied", err)
	}
	if strings.Contains(err.Error(), "external-id-secret") {
		t.Fatalf("error leaked external_id: %q", err.Error())
	}
}

func TestProviderFactoryDiscoverRepositoriesErrors(t *testing.T) {
	t.Parallel()

	if _, err := (providerFactory{}).DiscoverRepositories(context.Background(), runtime.TargetConfig{
		Provider: oci.ProviderDockerHub,
	}); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("unsupported provider error = %v", err)
	}

	if _, err := (providerFactory{}).DiscoverRepositories(context.Background(), runtime.TargetConfig{
		Provider: oci.ProviderECR,
		TLS:      runtime.TLSConfig{CACertPath: filepath.Join(t.TempDir(), "missing.pem")},
	}); err == nil || !strings.Contains(err.Error(), "resolve OCI registry TLS client") {
		t.Fatalf("TLS error = %v", err)
	}
}
