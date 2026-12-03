// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ghcr

import "testing"

func TestRepositoryNameNormalizesOwnerAndImage(t *testing.T) {
	t.Parallel()

	got, err := RepositoryName(" Owner/Image ")
	if err != nil {
		t.Fatalf("RepositoryName() error = %v", err)
	}
	if got != "owner/image" {
		t.Fatalf("RepositoryName() = %q, want owner/image", got)
	}
}

func TestRepositoryIdentityUsesGHCRProvider(t *testing.T) {
	t.Parallel()

	identity, err := RepositoryIdentity("owner/image")
	if err != nil {
		t.Fatalf("RepositoryIdentity() error = %v", err)
	}
	if identity.Provider != "ghcr" {
		t.Fatalf("Provider = %q", identity.Provider)
	}
	if identity.Registry != RegistryHost {
		t.Fatalf("Registry = %q, want %q", identity.Registry, RegistryHost)
	}
	if identity.Repository != "owner/image" {
		t.Fatalf("Repository = %q, want owner/image", identity.Repository)
	}
}

func TestRepositoryNameRejectsInvalidNames(t *testing.T) {
	t.Parallel()

	for _, input := range []string{"", "image", "owner//image"} {
		if _, err := RepositoryName(input); err == nil {
			t.Fatalf("RepositoryName(%q) error = nil", input)
		}
	}
}

func TestOrgNameNormalizesValidOrgs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		input string
		want  string
	}{
		{input: "Example-Org", want: "example-org"},
		{input: "  EXAMPLE_ORG.1  ", want: "example_org.1"},
		{input: "org123", want: "org123"},
	}
	for _, tc := range cases {
		got, err := OrgName(tc.input)
		if err != nil {
			t.Fatalf("OrgName(%q) error = %v", tc.input, err)
		}
		if got != tc.want {
			t.Fatalf("OrgName(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestOrgNameRejectsInvalidOrgs(t *testing.T) {
	t.Parallel()

	invalid := []string{
		"",
		"   ",
		"example/org",
		"example\\org",
		"example org",
		"example\torg",
		".",
		"..",
		"example?org=1",
		"example#frag",
		"example%2forg",
		"user@example",
		"example:8080",
	}
	for _, input := range invalid {
		if got, err := OrgName(input); err == nil {
			t.Fatalf("OrgName(%q) = %q, error = nil", input, got)
		}
	}
}

func TestOrgScopeIDFormatsCanonicalScope(t *testing.T) {
	t.Parallel()

	got, err := OrgScopeID(" Example-Org ")
	if err != nil {
		t.Fatalf("OrgScopeID() error = %v", err)
	}
	if want := "oci-registry://ghcr.io/example-org"; got != want {
		t.Fatalf("OrgScopeID() = %q, want %q", got, want)
	}
	if _, err := OrgScopeID("bad/org"); err == nil {
		t.Fatal("OrgScopeID(bad/org) error = nil")
	}
}
