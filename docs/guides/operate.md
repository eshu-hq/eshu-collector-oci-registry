# Operate

What you'll actually see once claims are running, and what every
ending means. Run states (`complete`, `partial`, `retryable`,
`terminal`) are explained in [concepts](../concepts/README.md).

## What you'll see from the host

Today the host passes one thing from each result to the work item: the
failure class, such as `registry_rate_limited`, `invalid_config`, or
`claim_deadline_exceeded`. The collector fills in source wait time,
fact counts, and `retry_after_seconds` (the wait it asks for before a
retry), but the worker doesn't record or honour them yet, so no
dashboard shows them. It also writes a JSON line per claim to stderr
with the outcome, scope, failure class, bounded `detail` (when a
fixed-vocabulary hint applies), operation, HTTP status, and fact
count, and no addresses, bodies, or secrets. A committed claim (`complete`, `partial`, or `unchanged`) reaches the
scope-cursor decision and adds one `scope_cursor` line carrying only a
closed decision token (`miss`, `unchanged`, `advanced`, or
`backstop_forced`, with an optional closed `reason` such as
`guard_mismatch` or `unconfirmed`). An unusable injected cursor logs
`ignored_invalid` before target resolution; a `retryable` or `terminal`
claim with a valid or absent cursor emits no `scope_cursor` line. The
host keeps only the byte count and drops the text, so that line helps
only in a local run (`collector --sdk-stdio < request.json`) or in tests. This collector
emits no metrics or spans of its own; the manifest declares
`eshu_dp_oci_registry_collector_`, but nothing emits under it yet.

## Failure classes

Terminal means stop until someone fixes something. Retryable means a
later attempt may succeed. The classes below come from `failure.go`
and `internal/regfail/failure.go`.

Terminal:

| Class | What happened |
| --- | --- |
| `invalid_config` | The activation config can't run (malformed target, conflicting fields, or an unset `*_env` reference) |
| `registry_auth_denied` | The registry refused the login (HTTP 401 or 403, including `list_org_packages` 403 with `detail: ghcr_org_packages_forbidden_check_packages_read` for missing `packages: read` / repository access, or `fetch_token` 403 on `ghcr.io`) or a `host_minted` GHCR target had a missing, empty, or scope-mismatched `host_github_app_token` (`operation: resolve_host_token`) |
| `registry_not_found` | The repository or GHCR organization doesn't exist there (HTTP 404) |
| `registry_terminal_failure` | Any other non-retryable registry failure, including HTTP 400 from GitHub's Packages REST API (`operation: list_org_packages`, `http_status: 400`, `detail: ghcr_org_packages_rejected_check_token_type` — e.g. when a GitHub App installation token is rejected and a classic PAT with `read:packages` via `bearer_token_env` is required) and malformed or cross-origin discovery pagination/redirects |
| `registry_canceled` | The claim's context was cancelled |
| `record_budget_exceeded` | Past the fact-count bound |
| `payload_budget_exceeded` | One fact past its payload-size bound |
| `result_budget_exceeded` | The encoded result past its size bound |

Retryable:

| Class | What happened |
| --- | --- |
| `claim_deadline_exceeded` | The claim deadline passed; no facts are returned |
| `registry_rate_limited` | The registry throttled the read (HTTP 429) |
| `registry_retryable_failure` | A transient transport error or a retryable status, including 408 and 5xx |

There's also `partial` to watch for, which isn't a failure at all:
the registry hid the Referrers API, the tag list outgrew the bounded
window, multi-repository discovery (account-wide ECR or org-wide
GHCR) hit the repository limit (`repository_list_truncated`), or a
tag or multi-arch child manifest couldn't be read
(`missing_manifest_digest`), and all four show up as
`oci_registry.warning` facts. A manifest whose content doesn't match
its digest is still `registry_terminal_failure`.
