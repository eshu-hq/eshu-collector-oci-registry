# eshu-collector-oci-registry Agent Rules

Standalone Eshu out-of-tree collector for OCI container registries (Docker Hub,
GHCR, ECR, ACR, GAR, Harbor, JFrog Artifactory). The binary serves one bounded
`collector-sdk/v1alpha1` claim over stdio (`--sdk-stdio`) and provides a `seed`
subcommand to install itself and the embedded `manifest.yaml`.

## Standalone Boundary

- Never import `github.com/eshu-hq/eshu/go/...` or another collector module.
- Never add `replace` directives to `go.mod`. Only published SDK modules
  (`eshu-sdk/collector`, `eshu-sdk/factschema`, `eshu-sdk/otel`,
  `eshu-sdk/runtimecontract`), OpenTelemetry/logr, AWS SDK v2 (for ECR), and
  `gopkg.in/yaml.v3` are permitted (`boundary_test.go` enforces this).
- Use `github.com/eshu-hq/eshu-sdk/collector/scopecursor` directly; do not
  vendor local copies.

## Telemetry, Tracing, and Logging Contract

- Bootstrap telemetry in `cmd/collector-oci-registry` with
  `github.com/eshu-hq/eshu-sdk/otel.BootstrapCollector` (leaving `seed`
  untouched). Extract W3C trace context from `request.trace_context` with
  `TRACEPARENT`/`TRACESTATE` environment fallback.
- Emit all live metrics under `manifest.yaml`'s
  `spec.telemetry.metricsPrefix` (`eshu_dp_oci_registry_collector_`) and relay
  them in `Result.Telemetry`.
- Always pass explicit histogram bucket boundaries
  (`metric.WithExplicitBucketBoundaries(...)`) on every seconds and bytes
  histogram; never rely on OTEL SDK default millisecond buckets.
- Enforce `limits.max_result_bytes` AFTER attaching `Result.Telemetry`; if
  attaching telemetry pushes the encoded wire JSON over budget, clear
  `result.Telemetry = nil` and log a bounded canonical `WARN` so facts survive.
- Always pass `context.WithoutCancel(ctx)` to both `rt.CollectTelemetry` and
  `rt.Shutdown`, logging any non-nil error via bounded `rt.Logger.WarnContext`
  (never raw `err.Error()`).
- Enforce strict closed-set `switch` allowlists on all metric labels, span
  attributes, and diagnostic reason codes. Never emit registry hosts,
  repositories, tags, digests, URIs, or credentials in labels or attributes.
- Emit real bracketed `oci_registry.*` spans (`oci_registry.claim`,
  `oci_registry.scan`) with `codes.Error` on failure paths and verify post-
  shutdown spans with `tracetest.SpanRecorder`.
- Wire `rt.Logger` into `oci/runtime.Source.Logger` so runtime scan and
  warning logs carry trace correlation.
- Keep `stdout` strictly single-document JSON `collector.Result` (with
  optional `cursor` and `telemetry`); keep `stderr` strictly canonical JSON.
  Install a no-op `otel.SetErrorHandler` and `otel.SetLogger(logr.Discard())`
  and never echo raw `err.Error()`, `OTEL_EXPORTER_OTLP_ENDPOINT`, hostile
  `protocol_version`, flags, URLs, or credentials on `stderr` or `stdout`.

## Quality and CI Gates

- Every `.go` file must carry the MIT SPDX header (`// SPDX-License-Identifier: MIT`
  and `// Copyright (c) 2025-2026 eshu-hq`) and stay at or below 500 lines.
- Every Go package directory must carry a `doc.go`.
- Never add `//nolint` directives, never add AI attribution, and never weaken
  parity, hostile-input, secret-safety, boundary, or coverage tests.
- Run `make ci` (vet, golangci-lint, gofumpt, `go mod tidy -diff`, 500-line
  cap, build, tests, `-race`, and coverage floor `>= 90.5%`) after the final
  edit before committing.
