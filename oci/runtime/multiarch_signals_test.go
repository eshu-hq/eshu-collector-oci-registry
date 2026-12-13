// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

func TestSourceAbortsOnTransientChildFailure(t *testing.T) {
	t.Parallel()

	fixture := newMultiarchFixture(t)
	fixture.client.manifestErrs[fixture.arm64] = registryHTTPError(503)
	source := runtimeTestSource(fixture.client)

	_, ok, err := source.Next(context.Background())
	if err != nil || ok {
		t.Fatalf("Next() = ok %v err %v, want the target skipped for a whole-repository retry", ok, err)
	}
}

func TestSourceTreatsEmptyChildBodyAsUnreadable(t *testing.T) {
	t.Parallel()

	fixture := newMultiarchFixture(t)
	empty := fixture.client.manifests[fixture.arm64]
	empty.Body = nil
	fixture.client.manifests[fixture.arm64] = empty
	collected := collectOnce(t, runtimeTestSource(fixture.client))

	warning := warningWithDigest(t, collected.Facts, oci.WarningMissingManifestDigest, fixture.arm64)
	if message, _ := warning.Payload["message"].(string); !strings.Contains(message, manifestFailureUnparseable) {
		t.Fatalf("warning message = %q, want the unparseable class", message)
	}
}

func TestSourceLogsManifestFailuresAndBoundsWithoutRegistryValues(t *testing.T) {
	t.Parallel()

	client := newMapRegistryClient()
	children := make([]any, 0, maxChildManifestsPerIndex+1)
	for i := range maxChildManifestsPerIndex + 1 {
		digest, _ := client.addImage(t, "", map[string]any{"os": "linux", "architecture": fmt.Sprintf("a%d", i)}, nil)
		children = append(children, map[string]any{"mediaType": oci.MediaTypeOCIImageManifest, "digest": digest, "size": 1})
	}
	client.addManifest(t, "v1", oci.MediaTypeOCIImageIndex, map[string]any{"schemaVersion": 2, "mediaType": oci.MediaTypeOCIImageIndex, "manifests": children})
	client.manifestErrs["gone"] = registryHTTPError(404)
	client.tags = []string{"gone", "v1"}
	digest := children[0].(map[string]any)["digest"].(string)
	client.referrers[digest] = distribution.ReferrersResponse{Truncated: true}

	var logs bytes.Buffer
	source := runtimeTestSource(client)
	source.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	collectOnce(t, source)

	output := logs.String()
	for _, want := range []string{
		`"failure_class":"registry_not_found"`,
		`"manifest_kind":"reference"`,
		fmt.Sprintf(`"child_manifests_skipped":%d`, 1),
		`"referrer_lists_truncated":1`,
	} {
		if !strings.Contains(output, want) {
			t.Errorf("logs missing %s:\n%s", want, output)
		}
	}
	// The new WARN lines must carry bounded classes only; the existing scan
	// completion line keeps its scope_id by design.
	for _, line := range strings.Split(output, "\n") {
		if !strings.Contains(line, `"level":"WARN"`) {
			continue
		}
		for _, leak := range []string{"team/api", "ghcr.io", "gone", "sha256:"} {
			if strings.Contains(line, leak) {
				t.Errorf("warn log leaked %q: %s", leak, line)
			}
		}
	}
}

func TestManifestFailureClass(t *testing.T) {
	t.Parallel()

	for err, want := range map[error]string{
		fmt.Errorf("x: %w", distribution.ErrResponseTooLarge): manifestFailureTooLarge,
		fmt.Errorf("x: %w", errManifestUnparseable):           manifestFailureUnparseable,
		registryHTTPError(403):                                "registry_auth_denied",
		errors.New("opaque"):                                  manifestFailureUnknown,
	} {
		if got := manifestFailureClass(err); got != want {
			t.Errorf("manifestFailureClass(%v) = %q, want %q", err, got, want)
		}
	}
}
