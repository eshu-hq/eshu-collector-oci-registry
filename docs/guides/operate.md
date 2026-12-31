# Operate

What you'll actually see once claims are running, and what every
ending means. Run states (`complete`, `partial`, `retryable`,
`terminal`) are explained in [concepts](../concepts/README.md).

## What you'll see from the host

The host records each claim's failure class (such as
`registry_rate_limited`, `invalid_config`, or
`claim_deadline_exceeded`), source latency (`source_latency_ms`), and
fact counts, and honours `retry_after_seconds` (capped to the host's
maximum retry-after delay) when pacing retries.

The collector bootstraps OpenTelemetry through `eshu-sdk/otel` on every
claim invocation (`--sdk-stdio`):

- **Metrics**: live bounded `eshu_dp_oci_registry_collector_*` counters
  and explicit-bucket histograms are captured in-process and relayed to
  the host in `Result.Telemetry`. If attaching telemetry would push the
  encoded wire result past `limits.max_result_bytes`, the collector drops
  `Result.Telemetry` and logs a bounded `WARN` so collected facts survive.
- **Traces**: real bracketed `oci_registry.claim` and `oci_registry.scan`
  spans are parented to the host W3C trace context (`request.trace_context`
  with `TRACEPARENT`/`TRACESTATE` environment fallback), mark failure
  paths with `codes.Error`, and flush within a bounded non-fatal timeout
  when OTLP export is enabled.
- **Logs**: every line written to stderr is canonical trace-correlated
  JSON (`timestamp`, `severity_text`, `message`, `service_name`,
  `service_namespace`, `component`, `runtime_role`, plus `trace_id`,
  `span_id`, and `severity_number` when tracing is active). This covers
  `oci/runtime` scan logs, the `oci_registry.claim` outcome line, and the
  `scope_cursor` decision line (`miss`, `unchanged`, `advanced`,
  `backstop_forced`, or `ignored_invalid`, with closed reason tokens such
  as `guard_mismatch` or `unconfirmed`). No raw URLs, provider bodies,
  hostile inputs, or credentials are echoed on stderr or stdout.

See [Telemetry reference](../reference/telemetry.md) for the exact metric
names, explicit histogram buckets, closed-set label vocabularies, span
attributes, and stderr log schema.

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
window (`tag_limit`, the bounded private-ECR `DescribeImages` 16-page
cap, or an `ecr:DescribeImages` access-denied fallback to
lexicographic order), multi-repository discovery (account-wide ECR or org-wide
GHCR) hit the repository limit (`repository_list_truncated`), or a
tag or multi-arch child manifest couldn't be read
(`missing_manifest_digest`), and all four show up as
`oci_registry.warning` facts. A manifest whose content doesn't match
its digest is still `registry_terminal_failure`.
