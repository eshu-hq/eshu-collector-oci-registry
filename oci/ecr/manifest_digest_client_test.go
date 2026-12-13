// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ecr

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

func newTestDistributionClient(t *testing.T, handler http.HandlerFunc) *distribution.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := distribution.NewClient(distribution.ClientConfig{
		BaseURL:  server.URL,
		Username: "AWS",
		Password: "secret-ecr-password",
		Client:   server.Client(),
	})
	if err != nil {
		t.Fatalf("distribution.NewClient() error = %v", err)
	}
	return client
}

func TestNewManifestDigestClientValidationAndNilGuards(t *testing.T) {
	t.Parallel()

	if _, err := NewManifestDigestClient(nil); err == nil {
		t.Fatal("NewManifestDigestClient(nil) error = nil, want error")
	}

	var nilClient *ManifestDigestClient
	if err := nilClient.Ping(context.Background()); err == nil {
		t.Fatal("nil.Ping() error = nil, want error")
	}
	if _, err := nilClient.ListTags(context.Background(), "team/api", 10); err == nil {
		t.Fatal("nil.ListTags() error = nil, want error")
	}
	if _, err := nilClient.GetBlob(context.Background(), "team/api", "sha256:abc"); err == nil {
		t.Fatal("nil.GetBlob() error = nil, want error")
	}
	if _, err := nilClient.ListReferrers(context.Background(), "team/api", "sha256:abc"); err == nil {
		t.Fatal("nil.ListReferrers() error = nil, want error")
	}
	if _, err := nilClient.GetManifest(context.Background(), "team/api", "v1"); err == nil {
		t.Fatal("nil.GetManifest() error = nil, want error")
	}
}

func TestManifestDigestClientCanonicalizesAllContentAddressedMediaTypes(t *testing.T) {
	t.Parallel()

	contentAddressedTypes := []string{
		oci.MediaTypeOCIImageManifest,
		oci.MediaTypeOCIImageIndex,
		oci.MediaTypeDockerImageManifest,
		oci.MediaTypeDockerManifestList,
		mediaTypeOCIArtifactManifest,
	}

	for _, mediaType := range contentAddressedTypes {
		t.Run("header_"+mediaType, func(t *testing.T) {
			t.Parallel()
			body := `{"schemaVersion":2,"config":{"digest":"sha256:1111111111111111111111111111111111111111111111111111111111111111"}}`
			wantDigest := computeSHA256Digest([]byte(body))

			base := newTestDistributionClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", mediaType+"; charset=utf-8")
				_, _ = w.Write([]byte(body))
			})
			client, err := NewManifestDigestClient(base)
			if err != nil {
				t.Fatalf("NewManifestDigestClient() error = %v", err)
			}
			resp, err := client.GetManifest(context.Background(), "team/api", "v1")
			if err != nil {
				t.Fatalf("GetManifest() error = %v", err)
			}
			if resp.Digest != wantDigest {
				t.Fatalf("Digest = %q, want %q", resp.Digest, wantDigest)
			}
			if string(resp.Body) != body {
				t.Fatalf("Body = %q, want %q", string(resp.Body), body)
			}
		})

		for _, headerCT := range []string{"", "application/json", "application/json; charset=utf-8"} {
			name := "body_" + mediaType + "_ct_" + strings.ReplaceAll(headerCT, " ", "_")
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				body := " \n{\"schemaVersion\":2,\"mediaType\":\"" + mediaType + "\"}\n"
				wantDigest := computeSHA256Digest([]byte(body))

				base := newTestDistributionClient(t, func(w http.ResponseWriter, r *http.Request) {
					if headerCT == "" {
						// Prevent net/http from sniffing a non-empty Content-Type.
						w.Header()["Content-Type"] = nil
					} else {
						w.Header().Set("Content-Type", headerCT)
					}
					_, _ = w.Write([]byte(body))
				})
				client, err := NewManifestDigestClient(base)
				if err != nil {
					t.Fatalf("NewManifestDigestClient() error = %v", err)
				}
				resp, err := client.GetManifest(context.Background(), "team/api", "v1")
				if err != nil {
					t.Fatalf("GetManifest() error = %v", err)
				}
				if resp.Digest != wantDigest {
					t.Fatalf("Digest = %q, want %q", resp.Digest, wantDigest)
				}
				if resp.MediaType != mediaType {
					t.Fatalf("MediaType = %q, want %q", resp.MediaType, mediaType)
				}
			})
		}
	}
}

func TestManifestDigestClientPromotesGenericHeaderWithDigestHeader(t *testing.T) {
	t.Parallel()

	body := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`
	wantDigest := computeSHA256Digest([]byte(body))

	base := newTestDistributionClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Docker-Content-Digest", wantDigest)
		_, _ = w.Write([]byte(body))
	})
	client, err := NewManifestDigestClient(base)
	if err != nil {
		t.Fatalf("NewManifestDigestClient() error = %v", err)
	}
	resp, err := client.GetManifest(context.Background(), "team/api", "v1")
	if err != nil {
		t.Fatalf("GetManifest() error = %v", err)
	}
	if resp.Digest != wantDigest {
		t.Fatalf("Digest = %q, want %q", resp.Digest, wantDigest)
	}
	if resp.MediaType != oci.MediaTypeOCIImageIndex {
		t.Fatalf("MediaType = %q, want %q", resp.MediaType, oci.MediaTypeOCIImageIndex)
	}
}

func TestManifestDigestClientDigestReferenceIntegrityGuard(t *testing.T) {
	t.Parallel()

	body := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","secretMarker":"do-not-leak-body"}`
	goodDigest := computeSHA256Digest([]byte(body))
	upperDigest := "sha256:" + strings.ToUpper(strings.TrimPrefix(goodDigest, "sha256:"))
	wrongDigest := "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"

	for _, ref := range []string{goodDigest, upperDigest} {
		t.Run("matching_"+ref[:15], func(t *testing.T) {
			t.Parallel()
			base := newTestDistributionClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
				_, _ = w.Write([]byte(body))
			})
			client, err := NewManifestDigestClient(base)
			if err != nil {
				t.Fatalf("NewManifestDigestClient() error = %v", err)
			}
			resp, err := client.GetManifest(context.Background(), "team/api", ref)
			if err != nil {
				t.Fatalf("GetManifest(%q) error = %v", ref, err)
			}
			if resp.Digest != goodDigest {
				t.Fatalf("Digest = %q, want %q", resp.Digest, goodDigest)
			}
		})
	}

	failCases := []struct {
		name string
		body string
		ref  string
	}{
		{
			name: "mismatched body fails closed",
			body: body,
			ref:  wrongDigest,
		},
		{
			name: "empty body for digest reference fails closed",
			body: "",
			ref:  goodDigest,
		},
	}

	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := newTestDistributionClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
				_, _ = w.Write([]byte(tc.body))
			})
			client, err := NewManifestDigestClient(base)
			if err != nil {
				t.Fatalf("NewManifestDigestClient() error = %v", err)
			}
			_, err = client.GetManifest(context.Background(), "private-org/secret-repo", tc.ref)
			if err == nil {
				t.Fatal("GetManifest() error = nil, want terminal integrity failure")
			}
			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) {
				t.Fatalf("error = %T (%v), want regfail.RegistryFailure", err, err)
			}
			if regErr.FailureClass() != regfail.RegistryFailureTerminal {
				t.Fatalf("FailureClass() = %q, want %q", regErr.FailureClass(), regfail.RegistryFailureTerminal)
			}
			if !errors.Is(err, distribution.ErrDigestIntegrity) {
				t.Fatalf("error = %v, want errors.Is distribution.ErrDigestIntegrity so the scan fails closed", err)
			}
			if regErr.FailureDetails() != "provider=ecr operation=get_manifest" {
				t.Fatalf("FailureDetails() = %q, want %q", regErr.FailureDetails(), "provider=ecr operation=get_manifest")
			}
			for _, leak := range []string{"do-not-leak-body", "secret-repo", "secret-ecr-password", "http://", tc.ref} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("error %q leaked sensitive value %q", err.Error(), leak)
				}
			}
		})
	}
}

func TestManifestDigestClientPresentHeaderDigestGuard(t *testing.T) {
	t.Parallel()

	body := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`
	goodDigest := computeSHA256Digest([]byte(body))
	upperDigest := "SHA256:" + strings.ToUpper(strings.TrimPrefix(goodDigest, "sha256:"))
	wrongDigest := "sha256:0000000000000000000000000000000000000000000000000000000000000000"

	t.Run("matching header digest succeeds", func(t *testing.T) {
		t.Parallel()
		base := newTestDistributionClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageManifest)
			w.Header().Set("Docker-Content-Digest", upperDigest)
			_, _ = w.Write([]byte(body))
		})
		client, err := NewManifestDigestClient(base)
		if err != nil {
			t.Fatalf("NewManifestDigestClient() error = %v", err)
		}
		resp, err := client.GetManifest(context.Background(), "team/api", "v1")
		if err != nil {
			t.Fatalf("GetManifest() error = %v", err)
		}
		if resp.Digest != upperDigest {
			t.Fatalf("Digest = %q, want %q", resp.Digest, upperDigest)
		}
	})

	for _, headerCT := range []string{oci.MediaTypeOCIImageManifest, "application/json"} {
		t.Run("conflicting header digest fails closed_"+headerCT, func(t *testing.T) {
			t.Parallel()
			base := newTestDistributionClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", headerCT)
				w.Header().Set("Docker-Content-Digest", wrongDigest)
				_, _ = w.Write([]byte(body))
			})
			client, err := NewManifestDigestClient(base)
			if err != nil {
				t.Fatalf("NewManifestDigestClient() error = %v", err)
			}
			_, err = client.GetManifest(context.Background(), "team/api", "v1")
			if err == nil {
				t.Fatal("GetManifest() error = nil, want terminal conflict failure")
			}
			var regErr regfail.RegistryFailure
			if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureTerminal {
				t.Fatalf("error = %v, want RegistryFailureTerminal", err)
			}
			if !errors.Is(err, distribution.ErrDigestIntegrity) {
				t.Fatalf("error = %v, want errors.Is distribution.ErrDigestIntegrity", err)
			}
			if strings.Contains(err.Error(), wrongDigest) || strings.Contains(err.Error(), goodDigest) {
				t.Fatalf("error %q leaked digest value", err.Error())
			}
		})
	}

	t.Run("present header digest on schema 1 returns as-is", func(t *testing.T) {
		t.Parallel()
		schema1Body := `{"schemaVersion":1,"name":"team/legacy","tag":"v1","signatures":[]}`
		base := newTestDistributionClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.docker.distribution.manifest.v1+prettyjws")
			w.Header().Set("Docker-Content-Digest", wrongDigest)
			_, _ = w.Write([]byte(schema1Body))
		})
		client, err := NewManifestDigestClient(base)
		if err != nil {
			t.Fatalf("NewManifestDigestClient() error = %v", err)
		}
		resp, err := client.GetManifest(context.Background(), "team/legacy", "v1")
		if err != nil {
			t.Fatalf("GetManifest() error = %v", err)
		}
		if resp.Digest != wrongDigest {
			t.Fatalf("Digest = %q, want %q", resp.Digest, wrongDigest)
		}
	})
}

func TestManifestDigestClientPreservesEmptyDigestForLegacyUnknownAndInvalidBodies(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		contentType string
		body        string
	}{
		{
			name:        "docker schema 1 json",
			contentType: "application/vnd.docker.distribution.manifest.v1+json",
			body:        `{"schemaVersion":1,"name":"team/legacy","tag":"v1"}`,
		},
		{
			name:        "docker schema 1 prettyjws",
			contentType: "application/vnd.docker.distribution.manifest.v1+prettyjws",
			body:        `{"schemaVersion":1,"name":"team/legacy","tag":"v1","signatures":[]}`,
		},
		{
			name:        "unknown media type",
			contentType: "application/vnd.example.custom.v1+json",
			body:        `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`,
		},
		{
			name:        "generic application/json without inner mediaType",
			contentType: "application/json",
			body:        `{"schemaVersion":2,"config":{}}`,
		},
		{
			name:        "empty body for tag reference",
			contentType: oci.MediaTypeOCIImageManifest,
			body:        "",
		},
		{
			name:        "malformed json body",
			contentType: oci.MediaTypeOCIImageManifest,
			body:        `{"schemaVersion":2`,
		},
		{
			name:        "json array body",
			contentType: oci.MediaTypeOCIImageManifest,
			body:        `[{"mediaType":"application/vnd.oci.image.manifest.v1+json"}]`,
		},
		{
			name:        "json null body",
			contentType: oci.MediaTypeOCIImageManifest,
			body:        `null`,
		},
		{
			name:        "json primitive string body",
			contentType: oci.MediaTypeOCIImageManifest,
			body:        `"not-an-object"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := newTestDistributionClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = w.Write([]byte(tc.body))
			})
			client, err := NewManifestDigestClient(base)
			if err != nil {
				t.Fatalf("NewManifestDigestClient() error = %v", err)
			}
			resp, err := client.GetManifest(context.Background(), "team/api", "v1")
			if err != nil {
				t.Fatalf("GetManifest() error = %v", err)
			}
			if resp.Digest != "" {
				t.Fatalf("Digest = %q, want empty string so runtime preserves warning or parse error", resp.Digest)
			}
		})
	}
}

func TestManifestDigestClientDelegatesDistributionOperationsAndErrors(t *testing.T) {
	t.Parallel()

	const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	base := newTestDistributionClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			w.WriteHeader(http.StatusOK)
		case "/v2/team/api/tags/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"team/api","tags":["v1","v2"]}`))
		case "/v2/team/api/blobs/" + digest:
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte(`{"config":{}}`))
		case "/v2/team/api/referrers/" + digest:
			w.Header().Set("Content-Type", oci.MediaTypeOCIImageIndex)
			_, _ = w.Write([]byte(`{"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:2222222222222222222222222222222222222222222222222222222222222222","size":42}]}`))
		case "/v2/team/api/manifests/missing":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	client, err := NewManifestDigestClient(base)
	if err != nil {
		t.Fatalf("NewManifestDigestClient() error = %v", err)
	}
	if err := client.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	tags, err := client.ListTags(context.Background(), "team/api", 10)
	if err != nil {
		t.Fatalf("ListTags() error = %v", err)
	}
	if !slices.Equal(tags.Tags, []string{"v1", "v2"}) {
		t.Fatalf("ListTags() = %v, want [v1 v2]", tags.Tags)
	}
	blob, err := client.GetBlob(context.Background(), "team/api", digest)
	if err != nil {
		t.Fatalf("GetBlob() error = %v", err)
	}
	if string(blob.Body) != `{"config":{}}` {
		t.Fatalf("GetBlob().Body = %q", string(blob.Body))
	}
	referrers, err := client.ListReferrers(context.Background(), "team/api", digest)
	if err != nil {
		t.Fatalf("ListReferrers() error = %v", err)
	}
	if len(referrers.Referrers) != 1 || referrers.Referrers[0].SizeBytes != 42 {
		t.Fatalf("ListReferrers() = %+v", referrers.Referrers)
	}
	_, err = client.GetManifest(context.Background(), "team/api", "missing")
	var regErr regfail.RegistryFailure
	if !errors.As(err, &regErr) || regErr.FailureClass() != regfail.RegistryFailureNotFound {
		t.Fatalf("GetManifest(missing) error = %v, want RegistryFailureNotFound", err)
	}
}
