// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/scopecursor"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

// runWithCursor serves one claim, optionally injecting a host cursor into the
// request config, and returns the decoded stdout wire result.
func runWithCursor(t *testing.T, baseURL string, injected *scopecursor.Update) (scopecursor.WireResult, string) {
	t.Helper()
	raw := requestFor(t, baseURL)
	if injected != nil {
		var request map[string]any
		if err := json.Unmarshal([]byte(raw), &request); err != nil {
			t.Fatal(err)
		}
		metadata := map[string]any{}
		for key, value := range injected.Metadata {
			metadata[key] = value
		}
		request["config"].(map[string]any)[scopecursor.HostConfigKey] = map[string]any{
			"cursor_value": injected.CursorValue, "metadata": metadata, "cas_version": 1,
		}
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		raw = string(encoded)
	}
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), nil, strings.NewReader(raw), &stdout, &stderr, getenv); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	decoder := json.NewDecoder(&stdout)
	decoder.DisallowUnknownFields()
	var wire scopecursor.WireResult
	if err := decoder.Decode(&wire); err != nil {
		t.Fatalf("stdout is not one wire result: %v (%s)", err, stdout.String())
	}
	return wire, stdout.String()
}

// TestRunClaimEmitsThenConfirmsCursorOnStdout proves the stdout wire shape
// end to end: the first claim advances the cursor with full facts, the second
// claim with that cursor injected reports unchanged with zero facts and the
// same cursor, and no credential or URL rides in the cursor.
func TestRunClaimEmitsThenConfirmsCursorOnStdout(t *testing.T) {
	t.Parallel()

	server := fakeRegistry(t)
	first, _ := runWithCursor(t, server.URL, nil)
	if first.State != sdk.ResultComplete || len(first.Facts) == 0 || first.Cursor == nil || first.Cursor.Hold {
		t.Fatalf("first = state %q facts %d cursor %+v, want complete+facts+advance", first.State, len(first.Facts), first.Cursor)
	}
	second, raw := runWithCursor(t, server.URL, first.Cursor)
	if second.State != sdk.ResultUnchanged || len(second.Facts) != 0 {
		t.Fatalf("second = state %q facts %d, want unchanged with zero facts", second.State, len(second.Facts))
	}
	if second.Cursor == nil || second.Cursor.CursorValue != first.Cursor.CursorValue ||
		second.Cursor.Metadata[scopecursor.MetaFullAt] != first.Cursor.Metadata[scopecursor.MetaFullAt] {
		t.Fatalf("second cursor = %+v, want the first cursor preserved", second.Cursor)
	}
	cursorJSON, err := json.Marshal(second.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"http", "pw-SECRET-123", "OCI_PASSWORD"} {
		if strings.Contains(string(cursorJSON), forbidden) || strings.Contains(raw, "pw-SECRET-123") {
			t.Fatalf("stdout leaks %q: %s", forbidden, raw)
		}
	}
}

// TestRunClaimTerminalResultCarriesNoCursorKey proves a failure result is
// byte-free of the cursor key even when a cursor was injected.
func TestRunClaimTerminalResultCarriesNoCursorKey(t *testing.T) {
	t.Parallel()

	raw := strings.Replace(requestFor(t, "http://127.0.0.1:1"), `"provider":"jfrog"`, `"provider":"example","host_scope_cursor":{"cursor_value":"x"}`, 1)
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), nil, strings.NewReader(raw), &stdout, &stderr, getenv); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if strings.Contains(stdout.String(), `"cursor"`) {
		t.Fatalf("terminal stdout carries a cursor: %s", stdout.String())
	}
}
