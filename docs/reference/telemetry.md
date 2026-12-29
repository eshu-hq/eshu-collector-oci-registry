# Telemetry reference: OCI registry collector

This collector uses `github.com/eshu-hq/eshu-sdk/otel.BootstrapCollector`
for every `--sdk-stdio` claim invocation. The `seed` subcommand installs
the binary and embedded manifest without initializing OTEL exporters.

## Transport and lifecycle

1. **Trace context extraction**: extracts W3C Trace Context from
   `request.trace_context` (`traceparent` and optional `tracestate`),
   falling back to `TRACEPARENT` and `TRACESTATE` environment variables
   when `request.trace_context` is absent.
2. **In-process metric relay**: records counters and explicit-bucket
   histograms into an in-process `sdkmetric.ManualReader`, snapshots them
   with `context.WithoutCancel(ctx)`, and attaches the validated delta to
   `Result.Telemetry` on stdout.
3. **Optional OTLP span export**: when `OTEL_EXPORTER_OTLP_ENDPOINT` is
   set to a valid, credential-free HTTP/HTTPS URL or bare `host:port`,
   exports spans via OTLP (`grpc` default or `http/protobuf`) and flushes
   on exit with `context.WithoutCancel(ctx)` under a bounded non-fatal
   timeout (default 500ms). Malformed or userinfo-bearing OTLP endpoints
   are rejected before dialing, logged as a bounded `WARN` without echoing
   the endpoint, and fall back to local in-process telemetry.
4. **Post-telemetry byte cap**: after attaching `Result.Telemetry`, the
   collector measures the full wire JSON (including any top-level
   `cursor` object) against `limits.max_result_bytes`. If attaching
   telemetry exceeds the budget, `Result.Telemetry` is cleared to `nil`
   and a bounded canonical `WARN` (`event: oci_registry.telemetry`,
   `reason: result_budget_exceeded`) is logged to stderr so collected
   facts and cursor updates survive.
5. **Stdio contract and silence guards**: `stdout` emits strictly one
   JSON `collector.Result` (with optional additive `cursor` and
   `telemetry` objects). `stderr` emits canonical JSON logs only. The
   entrypoint installs a no-op `otel.SetErrorHandler` and
   `otel.SetLogger(logr.Discard())` so internal OTEL SDK errors never
   print unstructured text or credentials to stderr.

## Metrics

All metrics are emitted under `manifest.yaml`'s
`spec.telemetry.metricsPrefix` (`eshu_dp_oci_registry_collector_`).
Every label value is normalized through a strict closed-set `switch`
allowlist; registry hosts, repositories, tags, digests, URIs, and
credentials are never placed in metric labels.

| Metric | Type | Unit | Labels (closed-set) | Explicit buckets |
| --- | --- | --- | --- | --- |
| `eshu_dp_oci_registry_collector_claims_total` | Int64Counter | `{claim}` | `provider`, `outcome`, `failure_class` | — |
| `eshu_dp_oci_registry_collector_claim_duration_seconds` | Float64Histogram | `s` | `provider`, `outcome` | `0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60` |
| `eshu_dp_oci_registry_collector_scan_duration_seconds` | Float64Histogram | `s` | `provider`, `mode` | `0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60` |
| `eshu_dp_oci_registry_collector_facts_total` | Int64Counter | `{fact}` | `provider`, `fact_kind` | — |
| `eshu_dp_oci_registry_collector_cursor_decisions_total` | Int64Counter | `{decision}` | `decision`, `reason` | — |
| `eshu_dp_oci_registry_collector_result_bytes` | Int64Histogram | `By` | `outcome` | `256, 1024, 4096, 16384, 65536, 262144, 1048576, 4194304` |

### Closed-set label vocabularies

- `provider`: `dockerhub`, `ecr`, `ghcr`, `harbor`, `jfrog`,
  `google_artifact_registry`, `azure_container_registry`, `unknown`
- `outcome`: `complete`, `partial`, `unchanged`, `retryable`, `terminal`,
  `canceled`, `error`
- `failure_class`: `none`, `invalid_config`, `claim_deadline_exceeded`,
  `record_budget_exceeded`, `payload_budget_exceeded`,
  `result_budget_exceeded`, `registry_auth_denied`, `registry_not_found`,
  `registry_rate_limited`, `registry_retryable_failure`,
  `registry_terminal_failure`, `registry_canceled`, `other`
- `fact_kind`: the seven `oci_registry.*` fact kinds in `manifest.yaml`,
  or `other`
- `mode`: `single_repo`, `discovery`
- `decision`: `miss`, `unchanged`, `advanced`, `held`, `ignored_invalid`,
  `backstop_forced`, `other`
- `reason`: `none`, `not_object`, `decode_failed`, `bounds_exceeded`,
  `invalid_timestamp`, `invalid_metadata`, `guard_mismatch`,
  `unconfirmed`, `other`

## Spans

| Span name | Parent | Bounded attributes | Failure status |
| --- | --- | --- | --- |
| `oci_registry.claim` | Host W3C trace context | `oci_registry.provider`, `oci_registry.outcome`, `oci_registry.failure_class` (on failure), `oci_registry.fact_count` (on commit), `oci_registry.cursor_decision` (when decided) | `codes.Error` with closed `failure_class` |
| `oci_registry.scan` | `oci_registry.claim` | `oci_registry.provider`, `oci_registry.scan_mode`, `oci_registry.tls_mode`, `oci_registry.fact_count` (on success) | `codes.Error` with closed `failure_class` |

`oci_registry.tls_mode` uses the closed set `system_roots`, `custom_ca`,
`insecure_skip_verify`, `unknown`.

## Structured logs (`stderr`)

Logs are emitted via `telemetrycontract.NewLoggerWithWriter` as one JSON
object per line on `stderr`:

- Base fields: `timestamp` (UTC RFC3339Nano), `severity_text`, `message`,
  `service_name` (`eshu-collector-oci-registry`), `service_namespace`
  (`eshu`), `component` (`collector`), `runtime_role` (`collector`).
- Trace correlation (when a span is active): `trace_id`, `span_id`,
  `severity_number`.
- Runtime and claim events:
  - `oci/runtime` scan completion (`INFO`), manifest unavailability
    (`WARN`), bounded collection window (`WARN`), and transient transport
    skips (`WARN`), correlated with the active `oci_registry.scan` span.
  - `event: oci_registry.claim` (`INFO` on commit, `WARN` on failure or
    cancellation) with bounded failure class, operation, HTTP status,
    detail token, and fact count.
  - `event: scope_cursor` (`INFO`) with closed `cursor_decision` and
    optional closed `reason`.
  - `event: oci_registry.telemetry` (`WARN`) when telemetry is dropped or
    OTLP export is disabled, using closed `reason` codes only.
  - `event: oci_registry.cli` / `oci_registry.request` /
    `oci_registry.encode` (`ERROR`) on invocation or wire-framing faults,
    using closed `reason` codes only.

Raw error strings from `BootstrapCollector`, `RequireProtocol`, CLI flag
parsing, config validation, and HTTP transport calls are never echoed to
`stderr` or `stdout`.
