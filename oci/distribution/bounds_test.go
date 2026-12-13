// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package distribution

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
)

func TestClientGetManifestRejectsOversizedBody(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
		w.Header().Set("Docker-Content-Digest", testDigest)
		_, _ = w.Write([]byte(`{"schemaVersion":2,"pad":"` + strings.Repeat("x", int(maxManifestReadBytes)) + `"}`))
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	_, err = client.GetManifest(context.Background(), "team/api", "latest")
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("GetManifest() error = %v, want ErrResponseTooLarge", err)
	}
}

func TestClientGetManifestAcceptsBodyAtLimit(t *testing.T) {
	t.Parallel()

	prefix := `{"schemaVersion":2,"pad":"`
	suffix := `"}`
	body := prefix + strings.Repeat("x", int(maxManifestReadBytes)-len(prefix)-len(suffix)) + suffix
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	manifest, err := client.GetManifest(context.Background(), "team/api", "latest")
	if err != nil {
		t.Fatalf("GetManifest() error = %v", err)
	}
	if got := int64(len(manifest.Body)); got != maxManifestReadBytes {
		t.Fatalf("len(body) = %d, want %d", got, maxManifestReadBytes)
	}
}

func TestClientListReferrersRejectsOversizedPage(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
		_, _ = w.Write([]byte(`{"schemaVersion":2,"manifests":[],"pad":"` + strings.Repeat("x", int(maxReferrersPageBytes)) + `"}`))
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	_, err = client.ListReferrers(context.Background(), "team/api", testDigest)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("ListReferrers() error = %v, want ErrResponseTooLarge", err)
	}
}
