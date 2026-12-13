// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package distribution

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
)

func referrerIndex(digests ...string) string {
	entries := make([]string, 0, len(digests))
	for _, digest := range digests {
		entries = append(entries, fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":10,"artifactType":"application/vnd.dev.sigstore.bundle.v0.3+json"}`, oci.MediaTypeOCIImageManifest, digest))
	}
	return `{"schemaVersion":2,"mediaType":"` + oci.MediaTypeOCIImageIndex + `","manifests":[` + strings.Join(entries, ",") + `]}`
}

func fakeDigest(fill byte) string {
	return "sha256:" + strings.Repeat(string(fill), 64)
}

func TestClientListReferrersFollowsSameHostLinkPagination(t *testing.T) {
	t.Parallel()

	endpoint := "/v2/team/api/referrers/" + testDigest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != endpoint {
			t.Fatalf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Set("Link", `<`+endpoint+`?page=2>; rel="next"`)
			_, _ = w.Write([]byte(referrerIndex(fakeDigest('1'))))
		case "2":
			_, _ = w.Write([]byte(referrerIndex(fakeDigest('2'))))
		default:
			t.Fatalf("unexpected page %q", r.URL.RawQuery)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	response, err := client.ListReferrers(context.Background(), "team/api", testDigest)
	if err != nil {
		t.Fatalf("ListReferrers() error = %v", err)
	}
	if response.Truncated || response.TagSchema {
		t.Fatalf("response = %+v, want complete referrers API response", response)
	}
	if len(response.Referrers) != 2 ||
		response.Referrers[0].Digest != fakeDigest('1') ||
		response.Referrers[1].Digest != fakeDigest('2') {
		t.Fatalf("referrers = %#v", response.Referrers)
	}
}

func TestClientListReferrersRefusesCrossHostLink(t *testing.T) {
	t.Parallel()

	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		_, _ = w.Write([]byte(referrerIndex(fakeDigest('9'))))
	}))
	defer other.Close()

	endpoint := "/v2/team/api/referrers/" + testDigest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
		w.Header().Set("Link", `<`+other.URL+endpoint+`?page=2>; rel="next"`)
		_, _ = w.Write([]byte(referrerIndex(fakeDigest('1'))))
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL, BearerToken: "secret"})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	response, err := client.ListReferrers(context.Background(), "team/api", testDigest)
	if err != nil {
		t.Fatalf("ListReferrers() error = %v", err)
	}
	if !response.Truncated {
		t.Fatal("Truncated = false, want true for an unsafe cross-host continuation")
	}
	if len(response.Referrers) != 1 {
		t.Fatalf("referrers = %#v, want only the first page", response.Referrers)
	}
	if otherHits.Load() != 0 {
		t.Fatalf("cross-host continuation was requested %d times", otherHits.Load())
	}
}

func TestClientListReferrersStopsOnCyclicLink(t *testing.T) {
	t.Parallel()

	endpoint := "/v2/team/api/referrers/" + testDigest
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
		w.Header().Set("Link", `<`+endpoint+`>; rel="next"`)
		_, _ = w.Write([]byte(referrerIndex(fakeDigest('1'))))
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	response, err := client.ListReferrers(context.Background(), "team/api", testDigest)
	if err != nil {
		t.Fatalf("ListReferrers() error = %v", err)
	}
	if !response.Truncated || hits.Load() != 1 {
		t.Fatalf("response = %+v hits = %d, want truncated after one request", response, hits.Load())
	}
}

func TestClientListReferrersBoundsPageCount(t *testing.T) {
	t.Parallel()

	endpoint := "/v2/team/api/referrers/" + testDigest
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := hits.Add(1)
		w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
		w.Header().Set("Link", fmt.Sprintf(`<%s?page=%d>; rel="next"`, endpoint, page+1))
		_, _ = w.Write([]byte(referrerIndex(fmt.Sprintf("sha256:%064x", page))))
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	response, err := client.ListReferrers(context.Background(), "team/api", testDigest)
	if err != nil {
		t.Fatalf("ListReferrers() error = %v", err)
	}
	if !response.Truncated {
		t.Fatal("Truncated = false, want true after the page bound")
	}
	if got := int(hits.Load()); got != maxReferrersPages {
		t.Fatalf("requests = %d, want %d", got, maxReferrersPages)
	}
	if len(response.Referrers) != maxReferrersPages {
		t.Fatalf("referrers = %d, want %d", len(response.Referrers), maxReferrersPages)
	}
}

func TestClientListReferrersDeduplicatesAcrossPages(t *testing.T) {
	t.Parallel()

	endpoint := "/v2/team/api/referrers/" + testDigest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", `<`+endpoint+`?page=2>; rel="next"`)
		}
		_, _ = w.Write([]byte(referrerIndex(fakeDigest('1'))))
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	response, err := client.ListReferrers(context.Background(), "team/api", testDigest)
	if err != nil {
		t.Fatalf("ListReferrers() error = %v", err)
	}
	if len(response.Referrers) != 1 || response.Truncated {
		t.Fatalf("response = %+v, want one deduplicated referrer", response)
	}
}

func TestClientListReferrersTruncatesOnMalformedLink(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
		w.Header().Set("Link", `<broken; rel="next"`)
		_, _ = w.Write([]byte(referrerIndex(fakeDigest('1'))))
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	response, err := client.ListReferrers(context.Background(), "team/api", testDigest)
	if err != nil {
		t.Fatalf("ListReferrers() error = %v", err)
	}
	if !response.Truncated || len(response.Referrers) != 1 {
		t.Fatalf("response = %+v, want truncated first page", response)
	}
}
