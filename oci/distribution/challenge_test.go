// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package distribution

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
)

func TestParseBearerChallenge(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		header string
		want   bearerChallenge
		ok     bool
	}{
		"full": {
			header: `Bearer realm="https://auth.example/token",service="registry.example",scope="repository:team/api:pull"`,
			want:   bearerChallenge{Realm: "https://auth.example/token", Service: "registry.example", Scope: "repository:team/api:pull"},
			ok:     true,
		},
		"case insensitive scheme and spaces": {
			header: `bearer realm="https://auth.example/token", service="registry.example"`,
			want:   bearerChallenge{Realm: "https://auth.example/token", Service: "registry.example"},
			ok:     true,
		},
		"comma inside quoted scope": {
			header: `Bearer realm="https://auth.example/token",scope="repository:a:pull,push"`,
			want:   bearerChallenge{Realm: "https://auth.example/token", Scope: "repository:a:pull,push"},
			ok:     true,
		},
		"basic challenge":  {header: `Basic realm="registry"`},
		"missing realm":    {header: `Bearer service="registry.example"`},
		"empty header":     {header: ""},
		"unterminated":     {header: `Bearer realm="https://auth.example/token`},
		"bare scheme only": {header: `Bearer`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := parseBearerChallenge(tc.header)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("parseBearerChallenge(%q) = %+v, %v; want %+v, %v", tc.header, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// tokenRegistry serves a Distribution registry that challenges every request
// without the current token and a token realm that mints it.
func tokenRegistry(t *testing.T, wantBasic bool) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var tokenHits, registryHits atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenHits.Add(1)
			user, pass, ok := r.BasicAuth()
			if wantBasic && (!ok || user != "u" || pass != "p") {
				t.Errorf("token request basic auth = %q/%q/%v", user, pass, ok)
			}
			scope := r.URL.Query().Get("scope")
			_, _ = w.Write([]byte(`{"token":"tok-` + strings.ReplaceAll(scope, ":", "-") + `"}`))
			return
		}
		registryHits.Add(1)
		repository := strings.TrimPrefix(r.URL.Path, "/v2/")
		repository = repository[:strings.Index(repository, "/manifests/")]
		scope := "repository:" + repository + ":pull"
		if r.Header.Get("Authorization") != "Bearer tok-"+strings.ReplaceAll(scope, ":", "-") {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+server.URL+`/token",service="registry.example",scope="`+scope+`"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
		w.Header().Set("Docker-Content-Digest", testDigest)
		_, _ = w.Write([]byte(`{"schemaVersion":2}`))
	}))
	return server, &tokenHits, &registryHits
}

func TestClientRefreshesBearerTokenOnChallenge(t *testing.T) {
	t.Parallel()

	server, tokenHits, registryHits := tokenRegistry(t, true)
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL, Username: "u", Password: "p"})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	for range 2 {
		manifest, err := client.GetManifest(context.Background(), "team/api", "latest")
		if err != nil {
			t.Fatalf("GetManifest() error = %v", err)
		}
		if manifest.Digest != testDigest {
			t.Fatalf("manifest digest = %q", manifest.Digest)
		}
	}
	if got := tokenHits.Load(); got != 1 {
		t.Fatalf("token requests = %d, want 1 (cached after first refresh)", got)
	}
	if got := registryHits.Load(); got != 3 {
		t.Fatalf("registry requests = %d, want 3 (challenge, retry, cached)", got)
	}
}

func TestClientKeepsBearerTokensPerRepository(t *testing.T) {
	t.Parallel()

	server, tokenHits, _ := tokenRegistry(t, false)
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	for _, repository := range []string{"team/api", "team/web", "team/api", "team/web"} {
		if _, err := client.GetManifest(context.Background(), repository, "latest"); err != nil {
			t.Fatalf("GetManifest(%s) error = %v", repository, err)
		}
	}
	if got := tokenHits.Load(); got != 2 {
		t.Fatalf("token requests = %d, want one per repository", got)
	}
}

func TestClientRetriesChallengeOnlyOnce(t *testing.T) {
	t.Parallel()

	var registryHits, tokenHits atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenHits.Add(1)
			_, _ = w.Write([]byte(`{"token":"never-accepted"}`))
			return
		}
		registryHits.Add(1)
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+server.URL+`/token",scope="repository:team/api:pull"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	_, err = client.GetManifest(context.Background(), "team/api", "latest")
	var httpErr httpx.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GetManifest() error = %v, want 401 after one refresh", err)
	}
	if registryHits.Load() != 2 || tokenHits.Load() != 1 {
		t.Fatalf("registry hits = %d token hits = %d, want 2 and 1", registryHits.Load(), tokenHits.Load())
	}
}

func TestClientRefusesInsecureRealmForHTTPSRegistry(t *testing.T) {
	t.Parallel()

	var tokenHits atomic.Int32
	realm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenHits.Add(1)
		_, _ = w.Write([]byte(`{"token":"leaked"}`))
	}))
	defer realm.Close()

	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+realm.URL+`/token"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer registry.Close()

	client, err := NewClient(ClientConfig{BaseURL: registry.URL, Username: "u", Password: "p", Client: registry.Client()})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if _, err := client.GetManifest(context.Background(), "team/api", "latest"); err == nil {
		t.Fatal("GetManifest() error = nil, want 401")
	}
	if tokenHits.Load() != 0 {
		t.Fatal("credentials were sent to a plain-HTTP realm for an HTTPS registry")
	}
}

func TestClientIgnoresBasicChallenge(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{BaseURL: server.URL, Username: "u", Password: "p"})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if _, err := client.GetManifest(context.Background(), "team/api", "latest"); err == nil {
		t.Fatal("GetManifest() error = nil, want 401")
	}
	if hits.Load() != 1 {
		t.Fatalf("registry hits = %d, want 1 (no retry for Basic challenges)", hits.Load())
	}
}

func TestRepositoryKeyFromPath(t *testing.T) {
	t.Parallel()

	for path, want := range map[string]string{
		"/v2/team/api/manifests/latest":        "team/api",
		"/v2/team/api/blobs/sha256:abc":        "team/api",
		"/v2/team/api/referrers/sha256:abc":    "team/api",
		"/v2/team/api/tags/list":               "team/api",
		"/prefix/v2/a/b/c/manifests/x":         "a/b/c",
		"/v2/":                                 "",
		"/v2/manifests/manifests/x":            "manifests",
		"/somewhere/else":                      "",
		"/v2/team/api/manifests/":              "team/api",
		"/v2/team/manifests-repo/manifests/v1": "team/manifests-repo",
	} {
		if got := repositoryKey(path); got != want {
			t.Errorf("repositoryKey(%q) = %q, want %q", path, got, want)
		}
	}
}
