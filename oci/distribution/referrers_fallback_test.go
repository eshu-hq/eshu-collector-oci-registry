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

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
)

func TestReferrersTagSchemaReference(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		digest string
		want   string
		ok     bool
	}{
		"sha256":           {digest: testDigest, want: "sha256-" + strings.Repeat("a", 64), ok: true},
		"uppercase hex":    {digest: "sha256:" + strings.Repeat("A", 64), want: "sha256-" + strings.Repeat("a", 64), ok: true},
		"sha512 truncated": {digest: "sha512:" + strings.Repeat("a", 128), want: "sha512-" + strings.Repeat("a", 64), ok: true},
		"no algorithm":     {digest: strings.Repeat("a", 64)},
		"bad hex":          {digest: "sha256:zz"},
		"empty":            {digest: ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := referrersTagSchemaReference(tc.digest)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("referrersTagSchemaReference(%q) = %q, %v; want %q, %v", tc.digest, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestClientListReferrersFallsBackToTagSchemaOn404(t *testing.T) {
	t.Parallel()

	fallbackTag := "sha256-" + strings.Repeat("a", 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/team/api/referrers/" + testDigest:
			http.NotFound(w, r)
		case "/v2/team/api/manifests/" + fallbackTag:
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
			_, _ = w.Write([]byte(referrerIndex(testReferrer)))
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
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
	if !response.TagSchema {
		t.Fatal("TagSchema = false, want true for the OCI 1.0 fallback tag")
	}
	if len(response.Referrers) != 1 || response.Referrers[0].Digest != testReferrer {
		t.Fatalf("referrers = %#v", response.Referrers)
	}
	if response.Referrers[0].ArtifactType == "" {
		t.Fatalf("referrer artifact type dropped: %#v", response.Referrers[0])
	}
}

func TestClientListReferrersReturnsOriginal404WhenFallbackTagMissing(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	_, err = client.ListReferrers(context.Background(), "team/api", testDigest)
	var httpErr httpx.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusNotFound || httpErr.Operation != "list_referrers" {
		t.Fatalf("ListReferrers() error = %#v, want list_referrers 404", err)
	}
}

func TestClientListReferrersDoesNotFallBackOnServerError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			t.Fatalf("fallback tag requested after a 5xx: %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if _, err := client.ListReferrers(context.Background(), "team/api", testDigest); err == nil {
		t.Fatal("ListReferrers() error = nil, want 502 failure")
	}
}
