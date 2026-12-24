// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package distribution

import (
	"strings"
	"testing"
	"time"

	"github.com/eshu-hq/eshu-sdk/collector/transport"
)

// TestSDKParseBaseURLRefusesHostileInputWithoutEchoing pins the shared
// ParseBaseURL the registry client validates its endpoint with: credentials,
// non-http(s) schemes, and malformed input are refused, and no error repeats
// the input.
func TestSDKParseBaseURLRefusesHostileInputWithoutEchoing(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"https://registry.example.invalid", "http://127.0.0.1:5000/", " https://registry.example.invalid/v2/ "} {
		if _, err := transport.ParseBaseURL("oci", raw); err != nil {
			t.Errorf("ParseBaseURL(%q) error = %v, want accepted", raw, err)
		}
	}
	for name, raw := range map[string]string{
		"blank":       "",
		"no scheme":   "registry.example.invalid",
		"no host":     "https://",
		"credentials": "https://user:SECRET-PW@registry.example.invalid",
		"file scheme": "file:///etc/passwd",
		"ftp scheme":  "ftp://registry.example.invalid",
		"bad port":    "https://registry.example.invalid:SECRET-PW",
		"control":     "https://registry.example.invalid/\x7f",
	} {
		_, err := transport.ParseBaseURL("oci", raw)
		if err == nil {
			t.Errorf("%s: ParseBaseURL(%q) error = nil, want a refusal", name, raw)
			continue
		}
		if strings.Contains(err.Error(), "SECRET-PW") {
			t.Errorf("%s: error echoes the input: %v", name, err)
		}
	}
}

// TestSDKRetryAfterIsBoundedAndDefaultClientHasATimeout pins the Retry-After
// parser (seconds, HTTP date, elapsed, malformed, hostile-large) and the
// default client timeout.
func TestSDKRetryAfterIsBoundedAndDefaultClientHasATimeout(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	for raw, want := range map[string]time.Duration{
		"":                              0,
		"30":                            30 * time.Second,
		"0":                             0,
		"-5":                            0,
		"abc":                           0,
		"Tue, 20 Oct 2026 12:01:00 GMT": time.Minute,
		"Tue, 20 Oct 2026 11:00:00 GMT": 0,
		"99999999999":                   transport.MaxRetryAfter,
	} {
		if got := transport.ParseRetryAfter(raw, now); got != want {
			t.Errorf("ParseRetryAfter(%q) = %v, want %v", raw, got, want)
		}
	}
	if got := transport.DefaultHTTPClient(0).Timeout; got != 30*time.Second {
		t.Errorf("DefaultHTTPClient(0).Timeout = %v, want 30s", got)
	}
	if got := transport.DefaultHTTPClient(time.Second).Timeout; got != time.Second {
		t.Errorf("DefaultHTTPClient(1s).Timeout = %v, want 1s", got)
	}
}
