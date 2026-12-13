// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/distribution"
)

type parsedManifest struct {
	MediaType    string
	ArtifactType string
	Annotations  map[string]string
	Subject      *oci.Descriptor
	Config       oci.Descriptor
	ConfigLabels map[string]string
	ImageConfig  oci.ImageConfig
	Layers       []oci.Descriptor
	Manifests    []oci.Descriptor
}

func parseManifest(response distribution.ManifestResponse) (string, parsedManifest, error) {
	var raw struct {
		MediaType    string            `json:"mediaType"`
		ArtifactType string            `json:"artifactType"`
		Annotations  map[string]string `json:"annotations"`
		Subject      *rawDescriptor    `json:"subject"`
		Config       rawDescriptor     `json:"config"`
		Layers       []rawDescriptor   `json:"layers"`
		Manifests    []rawDescriptor   `json:"manifests"`
	}
	if len(response.Body) > 0 {
		if err := json.Unmarshal(response.Body, &raw); err != nil {
			return "", parsedManifest{}, err
		}
	}
	mediaType := cleanMediaType(response.MediaType)
	if mediaType == "" {
		mediaType = strings.TrimSpace(raw.MediaType)
	}
	parsed := parsedManifest{
		MediaType:    mediaType,
		ArtifactType: strings.TrimSpace(raw.ArtifactType),
		Annotations:  raw.Annotations,
		Config:       raw.Config.descriptor(),
		Layers:       rawDescriptors(raw.Layers),
		Manifests:    rawDescriptors(raw.Manifests),
	}
	if raw.Subject != nil && strings.TrimSpace(raw.Subject.Digest) != "" {
		subject := raw.Subject.descriptor()
		parsed.Subject = &subject
	}
	return mediaType, parsed, nil
}

func manifestDigest(response distribution.ManifestResponse) (string, string, bool) {
	digest := strings.TrimSpace(response.Digest)
	if digest != "" {
		return digest, "", true
	}
	if len(response.Body) == 0 {
		return "", "", false
	}
	return bodyDigest(response.Body), oci.WarningComputedManifestDigest, true
}

// bodyDigest returns the sha256 content digest of a manifest body, the only
// digest algorithm descriptor identity accepts.
func bodyDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

type rawDescriptor struct {
	MediaType    string            `json:"mediaType"`
	Digest       string            `json:"digest"`
	Size         int64             `json:"size"`
	ArtifactType string            `json:"artifactType"`
	Annotations  map[string]string `json:"annotations"`
	Platform     struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant"`
		OSVersion    string `json:"os.version"`
	} `json:"platform"`
}

func (d rawDescriptor) descriptor() oci.Descriptor {
	return oci.Descriptor{
		Digest:       d.Digest,
		MediaType:    d.MediaType,
		SizeBytes:    d.Size,
		ArtifactType: d.ArtifactType,
		Annotations:  d.Annotations,
		Platform: oci.Platform{
			OS:           d.Platform.OS,
			Architecture: d.Platform.Architecture,
			Variant:      d.Platform.Variant,
			OSVersion:    d.Platform.OSVersion,
		},
	}
}

func rawDescriptors(raw []rawDescriptor) []oci.Descriptor {
	descriptors := make([]oci.Descriptor, 0, len(raw))
	for _, descriptor := range raw {
		descriptors = append(descriptors, descriptor.descriptor())
	}
	return descriptors
}

func cleanMediaType(raw string) string {
	before, _, _ := strings.Cut(strings.TrimSpace(raw), ";")
	return strings.TrimSpace(before)
}

func mediaFamily(mediaType string) string {
	switch cleanMediaType(mediaType) {
	case oci.MediaTypeOCIImageIndex, oci.MediaTypeDockerManifestList:
		return "image_index"
	case oci.MediaTypeOCIImageManifest, oci.MediaTypeDockerImageManifest:
		return "image_manifest"
	default:
		return "descriptor"
	}
}
