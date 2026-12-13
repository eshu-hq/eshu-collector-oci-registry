// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
)

const maxOCIImageConfigBlobBytes int64 = 1 << 20

// configProvenance reads the bounded image config blob for a manifest and
// returns its labels plus its platform and created fields. An unavailable or
// oversized blob yields a config warning instead of failing the scan.
func (s *Source) configProvenance(
	ctx context.Context,
	client RegistryClient,
	target TargetConfig,
	collectorInstanceID string,
	generationID string,
	observedAt time.Time,
	config oci.Descriptor,
) (map[string]string, oci.ImageConfig, []sdk.Fact, error) {
	if config.Digest == "" {
		return nil, oci.ImageConfig{}, nil, nil
	}
	if config.SizeBytes > maxOCIImageConfigBlobBytes {
		warning, err := s.warningFact(
			target,
			collectorInstanceID,
			generationID,
			observedAt,
			oci.WarningConfigBlobOversized,
			"image config blob exceeds bounded provenance label read limit",
			config.Digest,
		)
		return nil, oci.ImageConfig{}, []sdk.Fact{warning}, err
	}

	var blobLabels map[string]string
	var imageConfig oci.ImageConfig
	var blobSize int64
	blob, err := client.GetBlob(ctx, target.Repository, config.Digest)
	if err == nil {
		blobSize = int64(len(blob.Body))
		if blobSize <= maxOCIImageConfigBlobBytes {
			blobLabels, imageConfig = parseImageConfig(blob.Body)
		}
	}
	if err != nil {
		warning, warningErr := s.warningFact(
			target,
			collectorInstanceID,
			generationID,
			observedAt,
			oci.WarningConfigBlobUnavailable,
			"image config blob unavailable for provenance label read",
			config.Digest,
		)
		return nil, oci.ImageConfig{}, []sdk.Fact{warning}, warningErr
	}
	if blobSize > maxOCIImageConfigBlobBytes {
		warning, warningErr := s.warningFact(
			target,
			collectorInstanceID,
			generationID,
			observedAt,
			oci.WarningConfigBlobOversized,
			"image config blob exceeds bounded provenance label read limit",
			config.Digest,
		)
		return nil, oci.ImageConfig{}, []sdk.Fact{warning}, warningErr
	}
	return blobLabels, imageConfig, nil, nil
}

// parseImageConfig decodes the labels and the platform and created fields of
// an OCI image config. A body that is not a JSON image config yields nothing.
func parseImageConfig(body []byte) (map[string]string, oci.ImageConfig) {
	var decoded struct {
		Created      string `json:"created"`
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant"`
		OSVersion    string `json:"os.version"`
		Config       struct {
			Labels map[string]string `json:"Labels"`
		} `json:"config"`
	}
	if len(body) == 0 {
		return nil, oci.ImageConfig{}
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, oci.ImageConfig{}
	}
	config := oci.ImageConfig{
		OS:           strings.TrimSpace(decoded.OS),
		Architecture: strings.TrimSpace(decoded.Architecture),
		Variant:      strings.TrimSpace(decoded.Variant),
		OSVersion:    strings.TrimSpace(decoded.OSVersion),
		Created:      strings.TrimSpace(decoded.Created),
	}
	if len(decoded.Config.Labels) == 0 {
		return nil, config
	}
	return decoded.Config.Labels, config
}
