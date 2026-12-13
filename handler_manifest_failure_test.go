// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"context"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

// TestHandleMarksUnreadableTagManifestPartial proves a tag whose manifest
// cannot be read (here a 404 after the tag list named it) no longer fails the
// claim: the scan continues, the missing_manifest_digest warning carries the
// gap, and the result is partial rather than complete.
func TestHandleMarksUnreadableTagManifestPartial(t *testing.T) {
	t.Parallel()

	client := fullHandlerClient(t)
	client.manifestErr = regfail.RegistryHTTPFailure("oci", "", "get_manifest", 404, httpx.HTTPError{Provider: "oci", StatusCode: 404, Operation: "get_manifest"})
	result, err := handlerWith(client).Handle(context.Background(), Request{
		ProtocolVersion: sdk.ProtocolVersionV1Alpha1,
		Claim:           handlerClaim(),
		Contract:        Contract(),
		Config:          handlerTargetConfig(),
	})
	if err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	if result.State != sdk.ResultPartial {
		t.Fatalf("State = %q, want partial (statuses=%+v)", result.State, result.Statuses)
	}
	found := false
	for _, fact := range result.Facts {
		if fact.Kind == FactKindWarning && fact.Payload["warning_code"] == "missing_manifest_digest" {
			found = true
		}
	}
	if !found {
		t.Fatal("partial result carries no missing_manifest_digest warning")
	}
	if _, err := sdk.NewValidator(Contract()).ValidateResult(result); err != nil {
		t.Fatalf("ValidateResult() error = %v", err)
	}
}
