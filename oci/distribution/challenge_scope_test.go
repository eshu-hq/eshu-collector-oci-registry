// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package distribution

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
)

// otherHostURL rewrites an httptest server URL from 127.0.0.1 to localhost,
// so a test gets a second hostname that still reaches the same listener.
func otherHostURL(t *testing.T, serverURL string) string {
	t.Helper()
	parsed, err := url.Parse(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Host = "localhost:" + parsed.Port()
	return parsed.String()
}

// TestClientSendsCredentialsOnlyToRegistryHostRealm proves a Bearer challenge
// whose realm is on another host gets an anonymous token request: the
// registry's configured credentials never leave the registry host, while a
// public cross-host realm still mints the pull token.
func TestClientSendsCredentialsOnlyToRegistryHostRealm(t *testing.T) {
	t.Parallel()

	var realmAuth, realmHits atomic.Int32
	realm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		realmHits.Add(1)
		if r.Header.Get("Authorization") != "" {
			realmAuth.Add(1)
		}
		_, _ = w.Write([]byte(`{"token":"anon"}`))
	}))
	defer realm.Close()
	realmURL := otherHostURL(t, realm.URL)

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer anon" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+realmURL+`/token",scope="repository:team/api:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
		w.Header().Set("Docker-Content-Digest", testDigest)
		_, _ = w.Write([]byte(`{"schemaVersion":2}`))
	}))
	defer registry.Close()

	client, err := NewClient(ClientConfig{BaseURL: registry.URL, Username: "u", Password: "p"})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if _, err := client.GetManifest(context.Background(), "team/api", "latest"); err != nil {
		t.Fatalf("GetManifest() error = %v, want the anonymous cross-host token to work", err)
	}
	if realmHits.Load() != 1 {
		t.Fatalf("realm requests = %d, want 1", realmHits.Load())
	}
	if realmAuth.Load() != 0 {
		t.Fatal("registry credentials were sent to a realm on another host")
	}
}

// TestClientIgnoresChallengeFromRedirectedHost proves only the registry host
// can trigger a token refresh: a 401 Bearer challenge from a redirect target
// (an object store, say) is not the registry's challenge, so it never mints a
// token with the registry's credentials.
func TestClientIgnoresChallengeFromRedirectedHost(t *testing.T) {
	t.Parallel()

	var tokenHits atomic.Int32
	var registry *httptest.Server
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+registry.URL+`/token",scope="repository:team/api:pull"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer store.Close()
	storeURL := otherHostURL(t, store.URL)

	registry = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenHits.Add(1)
			_, _ = w.Write([]byte(`{"token":"minted"}`))
			return
		}
		http.Redirect(w, r, storeURL+"/object", http.StatusTemporaryRedirect)
	}))
	defer registry.Close()

	client, err := NewClient(ClientConfig{BaseURL: registry.URL, Username: "u", Password: "p"})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if _, err := client.GetManifest(context.Background(), "team/api", "latest"); err == nil {
		t.Fatal("GetManifest() error = nil, want the redirect target's 401")
	}
	if got := tokenHits.Load(); got != 0 {
		t.Fatalf("token requests = %d, want 0 for a challenge from a redirected host", got)
	}
}

// TestFetchBearerTokenBoundsResponse proves a token service cannot make the
// collector buffer an unbounded response body.
func TestFetchBearerTokenBoundsResponse(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"token":"` + strings.Repeat("a", maxTokenResponseBytes+1) + `"}`))
	}))
	defer server.Close()

	_, err := FetchBearerToken(context.Background(), TokenConfig{Realm: server.URL})
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("FetchBearerToken() error = %v, want ErrResponseTooLarge", err)
	}
}
