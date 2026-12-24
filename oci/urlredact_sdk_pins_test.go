// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package oci

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/eshu-hq/eshu-sdk/collector/urlredact"
)

// TestSDKURLRedactKeepsTheCopiedAuthorityContract pins the shared urlredact
// helpers this package sanitizes URLs with: credentials in a hidden opaque
// authority are still caught, an unparseable value fails closed, and no error
// repeats the input.
func TestSDKURLRedactKeepsTheCopiedAuthorityContract(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"https://user:pass@example.com/x", true},
		{"https://example.com/x", false},
		{"svc:PASSWORD@h.internal:5432/tool", true},
		{"mailto:user@example.com", true},
		{"http://exa mple.com", true},
		{"mcp:tool/name", false},
		{"pkg:npm/lodash@4.17.21", false},
	} {
		if got := urlredact.CarriesUserinfo(tc.value); got != tc.want {
			t.Errorf("CarriesUserinfo(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}

	parsed, rewritten, err := urlredact.Authority("svc:PASSWORD@h.internal:5432/tool")
	if err != nil || !rewritten || parsed.User == nil {
		t.Errorf("Authority(opaque authority) = %v, %v, %v, want a rewritten value with userinfo", parsed, rewritten, err)
	}
	if _, rewritten, err := urlredact.Authority("svc:PASS@wo rd/x"); err == nil || !rewritten || strings.Contains(err.Error(), "wo rd") {
		t.Errorf("Authority(bad re-parse) rewritten=%v err=%v, want a failure that does not echo the input", rewritten, err)
	}
	if _, rewritten, err := urlredact.Authority("http://exa mple.com"); err == nil || rewritten || err.Error() != "parse value: parse: invalid character in host name" {
		t.Errorf("Authority(unparseable) rewritten=%v err=%v, want the fixed redacted message", rewritten, err)
	}

	// Built from parts so the static checker does not flag the deliberately
	// unparseable literal.
	_, envelope := url.Parse(strings.Join([]string{"http://exa", " mple.com"}, ""))
	for _, tc := range []struct {
		err  error
		want string
	}{
		{envelope, "invalid character in host name"},
		{url.EscapeError("%"), "invalid URL escape"},
		{errors.New("empty url"), "empty url"},
		{errors.New(`invalid port ":secret" after host`), "invalid port after host"},
		{errors.New("invalid host: zone secret"), "invalid host"},
		{errors.New("some new Go release wording"), "malformed URL"},
	} {
		if got := urlredact.ParseErrorReason(tc.err); got != tc.want {
			t.Errorf("ParseErrorReason(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
