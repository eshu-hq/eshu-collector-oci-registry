// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package distribution

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
)

func TestClientRealmAllowed(t *testing.T) {
	t.Parallel()

	https, err := NewClient(ClientConfig{BaseURL: "https://registry.example"})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	plain, err := NewClient(ClientConfig{BaseURL: "http://localhost:5000"})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	for name, tc := range map[string]struct {
		client *Client
		realm  string
		want   bool
	}{
		"https realm for https registry":    {https, "https://auth.example/token", true},
		"http realm for https registry":     {https, "http://auth.example/token", false},
		"http realm for http registry":      {plain, "http://localhost:5001/token", true},
		"non-http realm":                    {https, "ftp://auth.example/token", false},
		"unparseable realm":                 {https, "https://[::1", false},
		"https realm for plain-HTTP origin": {plain, "https://auth.example/token", true},
	} {
		if got := tc.client.realmAllowed(tc.realm); got != tc.want {
			t.Errorf("%s: realmAllowed(%q) = %v, want %v", name, tc.realm, got, tc.want)
		}
	}
}

func TestClientDoesNotRefreshForPing(t *testing.T) {
	t.Parallel()

	var tokenHits int
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenHits++
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+server.URL+`/token"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if err := client.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if tokenHits != 0 {
		t.Fatalf("token requests = %d, want 0 for the /v2/ ping", tokenHits)
	}
}

func TestClientKeepsOriginal401WhenTokenFetchFails(t *testing.T) {
	t.Parallel()

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+server.URL+`/token",scope="repository:team/api:pull"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	_, err = client.GetManifest(context.Background(), "team/api", "latest")
	if err == nil || !strings.Contains(err.Error(), "registry_auth_denied") {
		t.Fatalf("GetManifest() error = %v, want the original 401 auth denial", err)
	}
}

func TestClientRejectsDeclaredOversizedContentLength(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
		w.Header().Set("Content-Length", strconv.FormatInt(maxManifestReadBytes+1, 10))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if _, err := client.GetManifest(context.Background(), "team/api", "latest"); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("GetManifest() error = %v, want ErrResponseTooLarge from the declared length", err)
	}
}

func TestClientTagSchemaFallbackErrors(t *testing.T) {
	t.Parallel()

	fallbackTag := "sha256-" + strings.Repeat("a", 64)
	for name, tc := range map[string]struct {
		handler func(http.ResponseWriter)
		check   func(error) bool
	}{
		"fallback tag server error": {
			handler: func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) },
			check:   func(err error) bool { return err != nil && strings.Contains(err.Error(), "registry_retryable_failure") },
		},
		"fallback tag not JSON": {
			handler: func(w http.ResponseWriter) { _, _ = w.Write([]byte("{broken")) },
			check:   func(err error) bool { return err != nil && strings.Contains(err.Error(), "decode OCI referrers") },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/manifests/"+fallbackTag) {
					tc.handler(w)
					return
				}
				http.NotFound(w, r)
			}))
			defer server.Close()
			client, err := NewClient(ClientConfig{BaseURL: server.URL})
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			if _, err := client.ListReferrers(context.Background(), "team/api", testDigest); !tc.check(err) {
				t.Fatalf("ListReferrers() error = %v", err)
			}
		})
	}
}

func TestReferrersTagSchemaSanitizesAlgorithm(t *testing.T) {
	t.Parallel()

	got, ok := referrersTagSchemaReference("sha256+b64:" + strings.Repeat("a", 64))
	if !ok || got != "sha256-b64-"+strings.Repeat("a", 64) {
		t.Fatalf("referrersTagSchemaReference() = %q, %v", got, ok)
	}
}
