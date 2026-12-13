# Facts reference: OCI registry collector

This table mirrors [manifest.yaml](../../manifest.yaml). The manifest
is the source of truth, so if you change one you need to update the
other in the same change.

| Fact kind | Schema | Confidence | One fact is |
| --- | --- | --- | --- |
| `oci_registry.repository` | `1.0.0` | `reported` | the repository itself |
| `oci_registry.image_tag_observation` | `1.0.0` | `reported` | one tag seen in the repository |
| `oci_registry.image_manifest` | `1.0.0` | `reported` | one image manifest |
| `oci_registry.image_index` | `1.0.0` | `reported` | one multi-platform image index |
| `oci_registry.image_descriptor` | `1.0.0` | `reported` | one referenced blob: layer, config, or platform entry |
| `oci_registry.image_referrer` | `1.0.0` | `reported` | one file attached to an image |
| `oci_registry.warning` | `1.0.0` | `reported` | something the registry hid or the read had to skip |

## Multi-arch images and provenance

When a tag resolves to an image index (a multi-arch build), the
collector fetches each child platform manifest by digest, then its
config blob and its referrers, so every platform carries the same
source and base-image provenance a single-arch image does. Each child
becomes its own `oci_registry.image_manifest` fact (with a blank
`source_tag` unless a tag names that digest directly), and the index
fact lists one `platform_manifests` entry per child: digest, media
type, `os`, `architecture`, `variant`, `os_version`, `config_digest`,
`created`, `base_image_name`, `base_image_digest`, `source_repository`,
and `source_revision`.

The fetch is bounded: index levels nested more than two deep, children
past 32 per index, and child fetches past 1024 per repository scan are
not fetched. They keep the platform selector the index gives them in
`platform_manifests`, and the scan logs the skipped count.

Manifest, index, and descriptor facts also carry the manifest's own
`annotations`, its `artifact_type` and `subject`, and from the image
config `os`, `architecture`, `variant`, and `created`. Provenance
fields come from the standard OCI annotation keys (manifest
annotations first, then the same keys as config labels):
`org.opencontainers.image.created`, `.source`, `.revision`,
`.licenses`, `.vendor`, `.base.name`, and `.base.digest`. Those keys,
plus the other allowlisted OCI and label-schema keys, keep their value
after URL sanitizing (userinfo and credential query parameters are
removed). Every other annotation or label key keeps only the value
`[redacted]`.

## Reads that fail

A tag or child manifest that can't be read (not found, refused,
oversized past 4 MiB, or not JSON) becomes an `oci_registry.warning`
with code `missing_manifest_digest`, scoped to the repository (and to
the child digest for a child), and the scan continues; the claim ends
`partial`. A transient failure (network error, 408, 429, 5xx) still
retries the whole repository, and manifest content that doesn't match
its digest still fails the claim closed. A child is hashed and checked
against the digest its index names, whatever digest header the
registry sends. Referrer lists follow
same-origin `Link: rel="next"` pages up to 16 pages and 1024 referrers.
When the Referrers API answers 404, the collector reads the OCI 1.0
fallback tag (`sha256-<hex>`) instead; those referrer facts record
`source_api_path` `/v2/<repository>/manifests/<alg>-<hex>`.

The component is `dev.eshu.collector.oci-registry`, version `0.3.0`,
collector kind `oci_registry`. It declares Eshu core `>=0.0.5 <0.2.0`
and speaks `collector-sdk/v1alpha1` over the process adapter.

Every kind above belongs to Eshu core, so the host won't accept it
without a producer grant. The seven requests live in
[grant.example.json](../../grant.example.json); see
[concepts](../concepts/README.md) for how grants and identity work,
and [seed and enable](../guides/seed-and-enable.md) for recording
them.
