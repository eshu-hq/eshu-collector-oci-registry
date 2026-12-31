// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package oci

import (
	"fmt"
	"net"
	"regexp"
	"strings"

	"github.com/eshu-hq/eshu-sdk/factschema/packageidentity"
)

var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// NormalizeRepositoryIdentity applies provider-neutral OCI repository identity
// rules before facts are assigned stable keys.
func NormalizeRepositoryIdentity(identity RepositoryIdentity) (NormalizedRepositoryIdentity, error) {
	provider := Provider(strings.TrimSpace(string(identity.Provider)))
	if provider == "" {
		return NormalizedRepositoryIdentity{}, fmt.Errorf("oci repository provider must not be blank")
	}
	registry := NormalizeRegistry(identity.Registry)
	if registry == "" {
		return NormalizedRepositoryIdentity{}, fmt.Errorf("oci repository registry must not be blank")
	}
	repository := strings.ToLower(strings.Trim(strings.TrimSpace(identity.Repository), "/"))
	if repository == "" {
		return NormalizedRepositoryIdentity{}, fmt.Errorf("oci repository name must not be blank")
	}
	repositoryID := fmt.Sprintf("oci-registry://%s/%s", registry, repository)
	return NormalizedRepositoryIdentity{
		Provider:     provider,
		Registry:     registry,
		Repository:   repository,
		RepositoryID: repositoryID,
		ScopeID:      repositoryID,
	}, nil
}

// NormalizeDescriptorIdentity applies digest and media-type validation for a
// descriptor observed in an OCI repository.
func NormalizeDescriptorIdentity(identity DescriptorIdentity) (NormalizedDescriptorIdentity, error) {
	repository, err := NormalizeRepositoryIdentity(identity.Repository)
	if err != nil {
		return NormalizedDescriptorIdentity{}, err
	}
	digest, err := normalizeDigest(identity.Digest)
	if err != nil {
		return NormalizedDescriptorIdentity{}, err
	}
	mediaType := strings.TrimSpace(identity.MediaType)
	if !validMediaType(mediaType) {
		return NormalizedDescriptorIdentity{}, fmt.Errorf("oci descriptor media type %q is invalid", identity.MediaType)
	}
	return NormalizedDescriptorIdentity{
		Repository:   repository,
		Digest:       digest,
		MediaType:    mediaType,
		DescriptorID: fmt.Sprintf("oci-descriptor://%s/%s@%s", repository.Registry, repository.Repository, digest),
	}, nil
}

// NormalizeRegistry strips URL scheme, userinfo, and trailing slashes from a
// registry host/prefix while lowercasing the host segment. It delegates to
// the shared factschema implementation so every collector keys registries
// the same way; the shared form folds ASCII A-Z only, leaving non-ASCII
// host bytes untouched.
func NormalizeRegistry(raw string) string {
	return packageidentity.NormalizeRegistry(raw)
}

// IsLoopbackHost reports whether host is "localhost" (case-insensitive) or a
// loopback IP literal such as 127.0.0.1 or ::1.
func IsLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func normalizeDigest(raw string) (string, error) {
	digest := strings.ToLower(strings.TrimSpace(raw))
	if !digestPattern.MatchString(digest) {
		return "", fmt.Errorf("oci descriptor digest %q is invalid", raw)
	}
	return digest, nil
}

func validMediaType(raw string) bool {
	mediaType := strings.TrimSpace(raw)
	if mediaType == "" || strings.Contains(mediaType, " ") {
		return false
	}
	kind, subtype, ok := strings.Cut(mediaType, "/")
	return ok && kind != "" && subtype != ""
}
