// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/jfrog"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
	sdkconformance "github.com/eshu-hq/eshu-sdk/collector/conformance"
)

const (
	producerFixturePath    = "testdata/contract-fixture.json"
	producerFixturePinPath = "testdata/contract-fixture.pin.json"
	producerPlaceholderURL = "https://oci-registry.example.test"
)

type rewriteHostTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = rt.target.Scheme
	cloned.URL.Host = rt.target.Host
	cloned.Host = rt.target.Host
	return rt.base.RoundTrip(cloned)
}

// TestProducerFixtureConformance proves deterministic, share-safe producer
// fixture emission across all seven declared OCI registry fact kinds through
// the real JFrog/OCI Distribution client and Handler.Handle pipeline, and
// verifies the committed fixture and SHA-256 pin against drift.
func TestProducerFixtureConformance(t *testing.T) {
	t.Parallel()

	const (
		repoKey    = "docker-local"
		repository = "team/app"
	)

	manifest := loadManifest(t)
	contract := Contract()
	schemas := conformancePayloadSchemas(t, manifest)

	server := startConformanceRegistry(t, repoKey, repository)
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	httpClient := &http.Client{
		Transport: rewriteHostTransport{
			target: serverURL,
			base:   server.Client().Transport,
		},
	}

	observedAt := time.Date(2026, 6, 19, 12, 0, 0, 0, time.UTC)
	distBase := producerPlaceholderURL + "/artifactory/api/docker/" + repoKey
	scopeID := "oci-registry://" + oci.NormalizeRegistry(distBase) + "/" + repository
	claim := sdk.Claim{
		ComponentID:   ComponentID,
		InstanceID:    "oci-conformance-test",
		CollectorKind: CollectorKind,
		SourceSystem:  SourceSystem,
		Scope:         sdk.Scope{ID: scopeID, Kind: "container_registry_repository"},
		SourceRunID:   "run-conformance-1",
		GenerationID:  "generation-conformance-1",
		WorkItemID:    "work-conformance-1",
		FencingToken:  "11",
		Attempt:       1,
		Deadline:      observedAt.Add(time.Hour),
		ConfigHandle:  "component-config:oci-registry-conformance",
	}
	targetConfig := map[string]any{
		"provider":       "jfrog",
		"base_url":       producerPlaceholderURL,
		"repository_key": repoKey,
		"repository":     repository,
		"tag_limit":      10,
		"visibility":     "private",
		"auth_mode":      "anonymous",
		"source_uri":     distBase + "/v2/" + repository,
	}

	handler := Handler{
		Now: func() time.Time { return observedAt },
		NewClient: runtime.ClientFactoryFunc(func(_ context.Context, target runtime.TargetConfig) (runtime.RegistryClient, error) {
			return jfrog.NewDistributionClient(jfrog.Config{
				BaseURL:       target.BaseURL,
				RepositoryKey: target.RepositoryKey,
				Client:        httpClient,
			})
		}),
	}

	collect := func() (sdk.Result, error) {
		result, err := handler.Handle(context.Background(), Request{
			ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
			Claim:           claim,
			Contract:        contract,
			Config:          targetConfig,
		})
		if err != nil {
			return sdk.Result{}, err
		}
		if result.State != sdk.ResultComplete {
			return sdk.Result{}, fmt.Errorf("Handle() state = %q, want %q (statuses=%+v)", result.State, sdk.ResultComplete, result.Statuses)
		}
		for i := range result.Statuses {
			if result.Statuses[i].SourceLatencyMS < 0 {
				return sdk.Result{}, fmt.Errorf("statuses[%d].SourceLatencyMS = %d, want >= 0", i, result.Statuses[i].SourceLatencyMS)
			}
			result.Statuses[i].SourceLatencyMS = 0
		}
		return result, nil
	}

	opts := sdkconformance.VerifyProducerFixtureOptions{
		ProducerFixtureOptions: sdkconformance.ProducerFixtureOptions{
			PayloadSchemas:    schemas,
			Contract:          &contract,
			Manifest:          &manifest,
			CoreFacts:         ociCoreFacts(manifest),
			ReservedFactKinds: FactKinds(),
			HostRewrites: map[string]string{
				server.URL:                       producerPlaceholderURL,
				"https://github.com/example/app": "https://git.example.test/example/app",
			},
			EnforcePlaceholderHosts: true,
		},
		Collect: collect,
	}

	update := os.Getenv("ESHU_UPDATE_PRODUCER_FIXTURE") == "1"
	var committedPin sdkconformance.ProducerFixturePin
	if !update {
		committedJSON, err := os.ReadFile(producerFixturePath)
		if err != nil {
			t.Fatalf("read %s: %v (run ESHU_UPDATE_PRODUCER_FIXTURE=1 go test -run TestProducerFixtureConformance ./... to generate)", producerFixturePath, err)
		}
		pinRaw, err := os.ReadFile(producerFixturePinPath)
		if err != nil {
			t.Fatalf("read %s: %v (run ESHU_UPDATE_PRODUCER_FIXTURE=1 go test -run TestProducerFixtureConformance ./... to generate)", producerFixturePinPath, err)
		}
		if err := json.Unmarshal(pinRaw, &committedPin); err != nil {
			t.Fatalf("unmarshal %s: %v", producerFixturePinPath, err)
		}
		opts.CommittedJSON = committedJSON
		opts.CommittedSHA256 = committedPin.SHA256
	}

	artifact, err := sdkconformance.VerifyProducerFixture(opts)
	if err != nil {
		t.Fatalf("VerifyProducerFixture() error = %v", err)
	}

	wantKinds := make([]string, 0, len(manifest.Spec.EmittedFacts))
	for _, family := range manifest.Spec.EmittedFacts {
		wantKinds = append(wantKinds, family.Kind)
	}
	slices.Sort(wantKinds)
	if !slices.Equal(artifact.FactKinds, wantKinds) {
		t.Fatalf("artifact.FactKinds = %v, want %v", artifact.FactKinds, wantKinds)
	}

	if update {
		writeProducerFixtureFiles(t, artifact)
		return
	}

	if committedPin.SchemaVersion != sdkconformance.ProducerFixturePinSchemaVersion {
		t.Fatalf("pin.SchemaVersion = %q, want %q", committedPin.SchemaVersion, sdkconformance.ProducerFixturePinSchemaVersion)
	}
	if committedPin.FixturePath != producerFixturePath {
		t.Fatalf("pin.FixturePath = %q, want %q", committedPin.FixturePath, producerFixturePath)
	}
	if committedPin.FactCount != artifact.FactCount {
		t.Fatalf("pin.FactCount = %d, want %d", committedPin.FactCount, artifact.FactCount)
	}
	if !slices.Equal(committedPin.FactKinds, artifact.FactKinds) {
		t.Fatalf("pin.FactKinds = %v, want %v", committedPin.FactKinds, artifact.FactKinds)
	}
	if committedPin.SHA256 != artifact.SHA256 {
		t.Fatalf("pin.SHA256 = %q, want %q", committedPin.SHA256, artifact.SHA256)
	}
}

func writeProducerFixtureFiles(t *testing.T, artifact sdkconformance.ProducerFixtureArtifact) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(producerFixturePath), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(producerFixturePath), err)
	}
	if err := os.WriteFile(producerFixturePath, artifact.CanonicalJSON, 0o600); err != nil {
		t.Fatalf("write %s: %v", producerFixturePath, err)
	}
	pinBytes, err := json.MarshalIndent(artifact.Pin(producerFixturePath), "", "  ")
	if err != nil {
		t.Fatalf("marshal pin: %v", err)
	}
	pinBytes = append(pinBytes, '\n')
	if err := os.WriteFile(producerFixturePinPath, pinBytes, 0o600); err != nil {
		t.Fatalf("write %s: %v", producerFixturePinPath, err)
	}
}
