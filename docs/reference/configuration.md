# Configuration reference: OCI registry collector

Start from the copyable [example config](../../config.example.yaml); component identity lives in the [manifest](../../manifest.yaml). For the facts these settings produce, see [facts](facts.md).

Copy `config.example.yaml`. It has three parts: `host` names the job
identity Eshu plans, `process` says how Eshu starts the binary, and
`config` holds the registry target. The `config` map is either one
target (below) or a `{"targets": [...]}` list, matched to the claim by
scope. Unknown keys are rejected, and the error never names the bad
key because it could be a pasted secret. If a config gets refused,
diff it against the example; that usually finds it faster than
guessing.

## Target settings

| Target key | What it does |
| --- | --- |
| `provider` | Registry provider: `dockerhub`, `ecr`, `ghcr`, `harbor`, `jfrog`, `google_artifact_registry`, or `azure_container_registry` |
| `registry`, `repository` | Registry host and repository path, for example `registry-1.docker.io` and `library/busybox`. On `ecr`, omitting `repository` enables account-wide repository discovery (`registry_id` + `region` or private ECR `registry` + `region`) |
| `registry_host` | Registry host for `google_artifact_registry` (`*-docker.pkg.dev`) and `azure_container_registry` (`*.azurecr.io`), or fallback alias for `registry` when `registry` is blank (also overrides the ECR distribution host when set) |
| `base_url` | Registry base URL for `harbor` (`https://` registry URL) and `jfrog` (Artifactory base URL, combined with `repository_key` to form `<base_url>/artifactory/api/docker/<repository_key>`) |
| `repository_key` | Required for `jfrog` targets; Artifactory Docker/OCI repository key appended under `/artifactory/api/docker/<repository_key>` |
| `region` | AWS region for `ecr` targets; required for account-wide ECR discovery and must match the region encoded in a private ECR host |
| `registry_id` | Optional ECR-only 12-digit AWS account ID. On private ECR hosts (`*.dkr.ecr.<region>.amazonaws.com`), `registry_id`, when set, must equal the host's account ID (including single-repository targets); account-wide discovery derives `registry_id` from the private ECR host when blank |
| `org` | Optional GHCR-only GitHub organization name (`provider: ghcr`, with `repository` omitted) that enables org-wide container-package discovery (`oci-registry://ghcr.io/<org>`) |
| `api_base_url` | Optional GHCR-only GitHub REST API base URL override for org discovery (defaults to `https://api.github.com`; requires `https://` for non-loopback hosts) |
| `scope_id` | Optional explicit scope ID; when set, must match the target's canonical derived scope (`oci-registry://<registry>/<repository>` for single-repo, `oci-registry://<registry>` for account-wide ECR discovery, `oci-registry://ghcr.io/<org>` for org-wide GHCR discovery) |
| `references` | Optional list of explicit tags or digest references to scan instead of listing repository tags (trimmed and deduplicated; rejected on multi-repository discovery targets) |
| `tag_limit` | Most tags to read per repository in one claim (default `20`, max `100`) |
| `repository_limit` | Most repositories to discover in account-wide ECR or org-wide GHCR mode (default `500`, max `2000`) |
| `assume_role` | Optional ECR-only cross-account AWS STS role config (`mode: central_assume_role`, `role_arn`, `external_id`); the IAM role account ID must match the target ECR account |
| `aws_profile` | Optional AWS shared-config profile name passed to the AWS SDK credential loader on `ecr` targets |
| `fencing_token` | Optional integer fencing token on the target config; during hosted claims, the claim's own `fencing_token` overrides this value on every emitted fact boundary |
| `visibility`, `auth_mode` | Whether the repository is public or private, and how to log in (`anonymous`, `credentialed`, or `host_minted` on `ghcr` targets) |
| `source_uri` | Required source address recorded on every fact; defaults to `oci://ghcr.io/<org>` on GHCR org-discovery targets, and fails fast when blank elsewhere |
| `username_env`, `password_env`, `bearer_token_env` | Names of environment variables that hold the login, see below |
| `tls_ca_cert_path` | Optional filesystem path to a PEM CA certificate bundle trusted in addition to the system root pool (for example a private or self-signed registry CA); rejected when `tls_insecure_skip_verify` is `true` |
| `tls_insecure_skip_verify` | Boolean (`false` default) disabling TLS server certificate verification for this target; intended for local or test registries only and rejected when `tls_ca_cert_path` is also set |
| `allow_empty_successor` | Leave it `false` unless an operator confirms an emptied repository is correct |
| `limits.*` | Size and time caps for one claim, see below |

The host may also send two standard extras next to `targets`: a
top-level `limits` object (the same four caps, in `snake_case` or
`camelCase`; a target's own caps win where set) and a
`host_github_app_token` object (`{token, scope_id}`). GHCR targets with
`auth_mode: host_minted` validate that `scope_id` matches the target's
canonical scope and spend `token` for GitHub Packages discovery and
GHCR pull-token exchange; all other targets accept and ignore
`host_github_app_token`. Any other extra key is still rejected.

`allow_empty_successor: true` is an explicit operator promise that an
empty or much smaller result is correct for that repository and may
replace the old one. Only a target with that promise gets that
treatment, so don't set it casually.

## Logins and credentials

Secrets never go in the config file. `username_env`, `password_env`,
and `bearer_token_env` name environment variables the worker process
already has, and each value must be a plain variable name. For Amazon
ECR, short-lived registry credentials are minted per claim from the
worker's AWS credentials (or via `assume_role` with
`mode: central_assume_role`, `role_arn`, and `external_id` for cross-account
reads), so you don't wire those by hand. Private ECR targets
(`*.dkr.ecr.<region>.amazonaws.com`) require `ecr:GetAuthorizationToken`
for OCI Distribution login, optional `ecr:DescribeImages` for
recency-ordered (`imagePushedAt` descending) tag selection when a
repository exceeds `tag_limit` (repositories within `tag_limit` stay on
a single bounded `/v2/<repo>/tags/list` call; if `ecr:DescribeImages`
is denied on a truncated repository, the collector falls back to the
bounded lexicographic Distribution tag list and emits a
`tag_list_truncated` warning), and `ecr:DescribeRepositories` when using account-wide
repository discovery; `oci/ecr.ManifestDigestClient` also wraps OCI
Distribution `GetManifest` to canonicalize content-addressed SHA-256
manifest and index digests locally when ECR omits
`Docker-Content-Digest`.
`public.ecr.aws` and custom/proxy hosts use OCI Distribution directly
without the private-ECR wrapper. For GitHub Container Registry
(`provider: ghcr`), use either `auth_mode: host_minted` (which spends
the host-injected `host_github_app_token` after verifying its `scope_id`,
cannot be combined with static credential env keys, and fails closed
with `registry_auth_denied` if missing or mismatched) or a static token
via `bearer_token_env` (which must be exported and non-empty). Org-wide
GHCR discovery (`org: example-org`) calls GitHub's Packages REST API
(`GET /orgs/{org}/packages?package_type=container`) and emits
`auth_mode: credentialed` on discovered repository facts. GitHub's
Packages REST API can reject GitHub App installation tokens
(`auth_mode: host_minted`) with HTTP `400` (or HTTP `403` when
`packages: read` or repository access is missing); when org-wide
discovery is rejected on App tokens, switch the target to a classic PAT
with `read:packages` via `bearer_token_env`.
When a generic registry answers with a Bearer token challenge, the
collector sends `username_env`/`password_env` only to a token realm on
the registry's own host. A realm on another host gets an anonymous
token request, so a private repository behind a token service on a
separate host fails as `registry_auth_denied`; use the provider adapter
for that registry (for example `provider: dockerhub`) or a
`bearer_token_env` token instead.
Public repositories can use `auth_mode: anonymous` with no login at
all. Either way, secret values never appear in facts, source
addresses, logs, or status messages.

## Time and size caps

Eshu gives each claim a deadline (the first lease expiry; heartbeat
messages don't extend it) and stops the process there. The collector
stops starting new registry calls shortly before the deadline, the
smaller of 2 seconds or 5% of the time left, and returns `retryable`
with `claim_deadline_exceeded` and no facts. You get a clear result
instead of a process stopped mid-request.

Size caps live under `limits`: `max_records_per_claim` (default `50000`,
ceiling `1000000`), `max_payload_bytes` for one fact (default `1 MiB`,
ceiling `16 MiB`), `max_result_bytes` for the whole result (default
`3 MiB`, ceiling `256 MiB`), and `claim_timeout_seconds` (default `300`,
ceiling `3600`). The `camelCase` spellings the
host sends also work. Every field is optional; a missing or
non-positive value falls back to the top-level limits, then to
built-in defaults. A repository with many tags can pass the host's
default 4 MiB output cap, so raise `process.stdout_limit_bytes` and
`limits.max_result_bytes` together. Multi-arch tags count more than
before: each fetched platform child adds its own manifest, config, and
layer facts, so a repository of multi-arch images may need higher
`max_records_per_claim` and `max_result_bytes`. The collector fails with
`result_budget_exceeded` rather than let the host drop an oversized
result.

## Switching from the built-in collector

| Setup value | Rule |
| --- | --- |
| `host.scope.id` | Must equal the old scope ID, `oci-registry://<registry>/<repository>`, or every stored key changes |
| `host.scope.kind` | Must be `container_registry_repository` |
| `host.sourceSystem` | Must be `oci_registry`, or the source label changes on every fact |
| Claim generation ID | Reuse the old generation on retry, so a repeated delivery stays a no-op |

## Pins

Exact versions from `go.mod`. Please don't substitute another SDK line.

| Module | Version |
| --- | --- |
| Go | `1.26.12` |
| `github.com/eshu-hq/eshu-sdk/collector` | `v0.6.1` |
| `github.com/eshu-hq/eshu-sdk/factschema` | `v0.4.0` |
| `github.com/eshu-hq/eshu-sdk/otel` | `v0.1.0` |
| `github.com/eshu-hq/eshu-sdk/runtimecontract` | `v0.6.1` |
| `github.com/aws/aws-sdk-go-v2` | `v1.51.1` (ECR login, AssumeRole, and repository discovery) |
| `github.com/aws/aws-sdk-go-v2/config` | `v1.34.2` |
| `github.com/aws/aws-sdk-go-v2/credentials` | `v1.22.2` |
| `github.com/aws/aws-sdk-go-v2/service/ecr` | `v1.72.2` |
| `github.com/aws/aws-sdk-go-v2/service/sts` | `v1.57.2` |
| `github.com/aws/smithy-go` | `v1.31.2` |
| `gopkg.in/yaml.v3` | `v3.0.1` |
