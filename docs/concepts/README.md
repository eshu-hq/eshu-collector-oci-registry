# Concepts: how the OCI registry collector works

One run covers one registry repository. Through bounded OCI
Distribution calls (that's the registry read protocol) it reads the
repository record, every tag in a bounded tag window, one manifest or
index per tag, the descriptors those files point to, and referrers. A
manifest describes one image and an index lists variants for different
platforms. Descriptors are layers and config blobs, identified by
digest. Referrers are extra files attached to an image, such as
signatures, reported through the Referrers API where the registry
offers it.

Unknown annotations, labels outside an allowlist, and web addresses
that carry credentials are replaced or dropped before anything leaves
the collector. You won't find them in a fact.

Seven registry flavours share the same read client: Docker Hub, GHCR,
Amazon ECR (where AWS credentials are minted per claim), JFrog
Artifactory, Harbor, Google Artifact Registry, and Azure Container
Registry. Small per-registry adapters translate addresses and logins,
and the scan itself stays shared, so a fix lands once. On private
Amazon ECR hosts (`*.dkr.ecr.<region>.amazonaws.com`), the
`oci/ecr.ManifestDigestClient` wrapper queries `/v2/<repo>/tags/list`
first and escalates to `ecr:DescribeImages` (ordered by `imagePushedAt`
descending) only when a repository exceeds `tag_limit` (falling back to
the bounded lexicographic Distribution tag list with a
`tag_list_truncated` warning if `ecr:DescribeImages` is denied), and
wraps OCI Distribution `GetManifest` to canonicalize content-addressed
SHA-256 manifest and index digests locally when ECR omits
`Docker-Content-Digest` (verifying digest integrity fail-closed).
Private ECR targets therefore require `ecr:GetAuthorizationToken`,
read-only pull permissions, optional `ecr:DescribeImages` (recommended
for recency-ordered selection on truncated repositories), and optional
`ecr:DescribeRepositories` for account-wide discovery. `public.ecr.aws`, custom/proxy hosts, and
the other six registry flavours use OCI Distribution directly.

## The facts

The full table lives in the [facts reference](../reference/facts.md). It mirrors `manifest.yaml`, so please update the two together; the manifest is the source of truth. All seven kinds are at schema
`1.0.0` with confidence `reported`, meaning the registry said so and
Eshu hasn't checked the bytes itself.


The component is `dev.eshu.collector.oci-registry`, version `0.4.0`,
collector kind `oci_registry`. It declares Eshu core `>=0.1.1 <0.2.0`
and speaks `collector-sdk/v1alpha1` over the process adapter.

## Following one claim through

The step-by-step flow is the
[claim lifecycle diagram](../diagrams/README.md#claim-lifecycle);
the wider picture is the
[system context](../diagrams/README.md#system-context).
A run ends as `complete`, `partial` (the registry hid the Referrers
API, the tag list passed the bounded window, or a tag or child
manifest couldn't be read; each becomes a warning fact), `retryable` (rate limits, network errors, server 5xx), or
`terminal` (login refused, missing repository, bad setup, spent
budget). A failed run returns no facts, and a cancelled run returns no
result at all.

## Skipping an unchanged repository

From version 0.4.0 the collector uses the host's scope cursor. Each run
still lists tags and reads manifests, then builds the freshness hint: a
digest over every `(repository, tag, manifest digest)`, every referrer
and every warning. A clean `complete` run stores that hint as the
cursor, together with a fingerprint of the non-secret setup (never a
credential or a URL with a login) and a `digest_version` tag. When the
next run finds the same hint, the same fingerprint and version, and a
last full emission under 24 hours old, it returns `unchanged` with no
facts instead of sending the whole repository again. A changed tag, a
new or removed referrer, an edited setup value, or a day passing sends
the full set again.

A `partial` run, or a `complete` run that carries any warning (such as
a truncated tag list or an unavailable config blob) or lacks a
freshness hint, keeps every fact and advances the cursor to the
unconfirmed sentinel `oci-registry-unconfirmed` (`hold: false`, with no
metadata). Overwriting any prior clean digest prevents a later recovery
run from matching the stale digest as `unchanged` and stranding the
graph on the degraded generation; a stored sentinel never matches a
subsequent run as `unchanged`, so the next clean run emits in full and
restores a confirmed digest. A `retryable` or `terminal` run sends no
cursor. The collector does not send HTTP `If-None-Match`; the registry
calls it makes carry no conditional-request support, so the saving is
emission and commit cost, not registry reads.

## Keeping your identity on a switch, and grants

If this replaces Eshu's built-in OCI registry collector for a
repository, a few setup values have to match the old ones or Eshu
treats the same repository as new data. The table is in
[configuration](../reference/configuration.md). Stored keys and fingerprints use
the same method as the built-in collector (the published
`factschema/identity.StableID`, which `oci/identity_sdk_golden_test.go` pins
against values from the original), so the same
inputs give you the same keys. Run only one of the two collectors per
repository.

All seven kinds belong to Eshu core, so the host refuses them without
a producer grant, which is written permission for this component to
publish that kind. `grant.example.json` lists the seven requests, each
tied to this component and version and scoped to `oci_registry`, and
`scripts/record-grants.sh` records them (it calls
`eshu component grant`). Core issues grants; this repo only ships the
request.

It never pushes, tags, or deletes anything in a registry, and it never
stores anything itself. It never imports Eshu core internals or
another collector, and `boundary_test.go` fails the build if that
changes. Beyond the SDK it uses the standard library, the AWS SDK for
ECR logins and repository discovery, and YAML parsing in tests. Secrets, credential-bearing
addresses, and unapproved labels stay out of facts, logs, and status
messages. The HTTP, TLS, retry, stable-id, URL-redaction, and seed
helpers come from the published `eshu-sdk/collector` and
`eshu-sdk/factschema` modules. `internal/regfail` is the one small package
that stays a local copy of a core helper, because the SDK does not publish a
registry-failure helper yet.

## Pictures

The diagrams for this page (system context and claim lifecycle) live
in one place: [diagrams](../diagrams/README.md#system-context) and
[the claim lifecycle](../diagrams/README.md#claim-lifecycle). Each
one has a short text version next to it.
