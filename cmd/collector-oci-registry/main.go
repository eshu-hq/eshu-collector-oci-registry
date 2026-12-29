// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	collector "github.com/eshu-hq/eshu-collector-oci-registry"
	sdk "github.com/eshu-hq/eshu-sdk/collector"
	"github.com/eshu-hq/eshu-sdk/collector/scopecursor"
	sdkseed "github.com/eshu-hq/eshu-sdk/collector/seed"
	sdkotel "github.com/eshu-hq/eshu-sdk/otel"
	"github.com/eshu-hq/eshu-sdk/runtimecontract/telemetrycontract"
	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"gopkg.in/yaml.v3"
)

const (
	serviceName      = "eshu-collector-oci-registry"
	serviceComponent = "collector"
	runtimeRole      = "collector"
)

var (
	silenceOTELOnce sync.Once
	versionOnce     sync.Once
	cachedVersion   string
)

type claimOptions struct {
	now                    func() time.Time
	disableGlobalProviders bool
	spanProcessor          sdktrace.SpanProcessor
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "seed" {
		if err := runSeed(args[1:], os.Stdout, os.Getenv); err != nil {
			fmt.Fprintf(os.Stderr, "collector-oci-registry: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if err := runClaimWithOptions(context.Background(), args, os.Stdin, os.Stdout, os.Stderr, os.Getenv, claimOptions{now: time.Now}); err != nil {
		os.Exit(1)
	}
}

func installOTELSilenceGuards() {
	silenceOTELOnce.Do(func() {
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {}))
		otel.SetLogger(logr.Discard())
	})
}

func manifestVersion() string {
	versionOnce.Do(func() {
		var doc struct {
			Metadata struct {
				Version string `yaml:"version"`
			} `yaml:"metadata"`
		}
		if err := yaml.Unmarshal(collector.ManifestYAML, &doc); err == nil {
			cachedVersion = strings.TrimSpace(doc.Metadata.Version)
		}
	})
	return cachedVersion
}

// run dispatches on the first argument: "seed" installs the binary and
// manifest, anything else serves one claim.
func run(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	getenv func(string) string,
) error {
	if len(args) > 0 && args[0] == "seed" {
		return runSeed(args[1:], stdout, getenv)
	}
	return runClaimWithOptions(ctx, args, stdin, stdout, stderr, getenv, claimOptions{
		now:                    time.Now,
		disableGlobalProviders: true,
	})
}

// runSeed implements `collector seed --dest DIR [--image-ref REF@sha256:DIGEST]`
// through the shared SDK seed command: it writes this binary (mode 0755) and
// the embedded manifest (mode 0644) into DIR atomically and idempotently, and
// stamps --image-ref, or COLLECTOR_IMAGE_REF when the flag is absent, into the
// manifest's artifact entry. An invalid reference fails before any file is
// written and the error never echoes it.
func runSeed(args []string, stdout io.Writer, getenv func(string) string) error {
	executable, err := os.Executable()
	if err != nil {
		return errors.New("seed: resolve own executable")
	}
	return sdkseed.Run(args, stdout, getenv, executable, collector.ManifestYAML)
}

func runClaimWithOptions(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	getenv func(string) string,
	opts claimOptions,
) error {
	installOTELSilenceGuards()
	if getenv == nil {
		getenv = os.Getenv
	}
	if opts.now == nil {
		opts.now = time.Now
	}

	flags := flag.NewFlagSet("collector-oci-registry", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	// --sdk-stdio is the documented process-adapter argument. Serving one
	// claim from stdin is the only claim mode, so the flag only has to parse.
	flags.Bool("sdk-stdio", true, "read one collector SDK host request from stdin")
	if err := flags.Parse(args); err != nil {
		logBoundedCLIError(ctx, stderr, "oci_registry.cli", "invalid_flags")
		return errors.New("invalid flags")
	}
	if flags.NArg() > 0 {
		logBoundedCLIError(ctx, stderr, "oci_registry.cli", "unexpected_argument")
		return errors.New("unexpected argument")
	}

	request, err := collector.ParseRequest(stdin)
	if err != nil {
		logBoundedCLIError(ctx, stderr, "oci_registry.request", classifyRequestError(err))
		return errors.New("invalid request")
	}

	tracedCtx, rt := bootstrapRuntime(ctx, stderr, getenv, request, opts)
	defer func() {
		if err := rt.Shutdown(context.WithoutCancel(tracedCtx)); err != nil {
			rt.Logger.WarnContext(
				context.WithoutCancel(tracedCtx),
				"collector telemetry shutdown failed",
				slog.String("event", "oci_registry.telemetry"),
				slog.String("reason", "shutdown_failed"),
			)
		}
	}()

	handler := collector.Handler{
		Getenv:           getenv,
		Now:              opts.now,
		Logger:           rt.Logger,
		Meter:            rt.Meter(""),
		Tracer:           rt.Tracer(""),
		CollectTelemetry: rt.CollectTelemetry,
	}
	result, update, err := handler.HandleWithCursor(tracedCtx, request)
	if err != nil {
		return errors.New("claim execution canceled")
	}
	// Encode refuses a cursor on a retryable or terminal result and
	// validates every cursor wire bound; its errors never echo cursor values.
	if err := scopecursor.Encode(stdout, result, update); err != nil {
		rt.Logger.ErrorContext(
			context.WithoutCancel(tracedCtx),
			"encode collector result failed",
			slog.String("event", "oci_registry.encode"),
			slog.String("reason", "encode_failed"),
		)
		return errors.New("encode result failed")
	}
	return nil
}

func bootstrapRuntime(
	ctx context.Context,
	stderr io.Writer,
	getenv func(string) string,
	request collector.Request,
	opts claimOptions,
) (context.Context, *sdkotel.CollectorRuntime) {
	sdkReq := sdk.Request{
		ProtocolVersion: request.ProtocolVersion,
		Claim:           request.Claim,
		Contract:        request.Contract,
		Config:          request.Config,
		TraceContext:    effectiveTraceContext(request.TraceContext, getenv),
	}

	endpoint, protocol, insecure, ok := safeOTLPConfig(getenv)
	if !ok {
		tracedCtx, rt := fallbackRuntime(ctx, stderr, sdkReq.TraceContext, opts.spanProcessor)
		rt.Logger.WarnContext(
			tracedCtx,
			"disabling OTLP trace export due to invalid configuration",
			slog.String("event", "oci_registry.telemetry"),
			slog.String("reason", "invalid_otlp_config"),
		)
		return tracedCtx, rt
	}

	cfg := sdkotel.CollectorConfig{
		ServiceName:            serviceName,
		ServiceVersion:         manifestVersion(),
		Component:              serviceComponent,
		RuntimeRole:            runtimeRole,
		LogWriter:              stderr,
		OTLPEndpoint:           endpoint,
		OTLPProtocol:           protocol,
		OTLPInsecure:           insecure,
		DisableGlobalProviders: opts.disableGlobalProviders,
	}
	tracedCtx, rt, err := sdkotel.BootstrapCollector(ctx, cfg, sdkReq)
	if err != nil {
		// Never log raw BootstrapCollector error: it may echo OTEL_EXPORTER_OTLP_ENDPOINT.
		fallbackCtx, fallbackRT := fallbackRuntime(ctx, stderr, sdkReq.TraceContext, opts.spanProcessor)
		fallbackRT.Logger.WarnContext(
			fallbackCtx,
			"disabling OTLP trace export after bootstrap failure",
			slog.String("event", "oci_registry.telemetry"),
			slog.String("reason", "otel_bootstrap_failed"),
		)
		return fallbackCtx, fallbackRT
	}
	if opts.spanProcessor != nil && rt.TracerProvider != nil {
		rt.TracerProvider.RegisterSpanProcessor(opts.spanProcessor)
	}
	return tracedCtx, rt
}

func effectiveTraceContext(reqTC *sdk.TraceContext, getenv func(string) string) *sdk.TraceContext {
	if reqTC != nil && strings.TrimSpace(reqTC.Traceparent) != "" {
		return reqTC
	}
	if getenv == nil {
		return reqTC
	}
	tp := strings.TrimSpace(getenv("TRACEPARENT"))
	if tp == "" {
		return reqTC
	}
	return &sdk.TraceContext{
		Traceparent: tp,
		Tracestate:  strings.TrimSpace(getenv("TRACESTATE")),
	}
}

func envOrProcess(getenv func(string) string, key string) string {
	if getenv != nil {
		if val := strings.TrimSpace(getenv(key)); val != "" {
			return val
		}
	}
	return strings.TrimSpace(os.Getenv(key))
}

// safeOTLPConfig validates OTLP endpoint and protocol configuration before
// calling BootstrapCollector so malformed or userinfo-bearing endpoints never
// reach OTLP dialers or error logs.
func safeOTLPConfig(getenv func(string) string) (string, sdkotel.OTLPProtocol, bool, bool) {
	ep := envOrProcess(getenv, "OTEL_EXPORTER_OTLP_ENDPOINT")
	if ep == "" {
		return "", "", false, true
	}
	if strings.ContainsAny(ep, "@ \t\r\n") {
		return "", "", false, false
	}
	for i := 0; i < len(ep); i++ {
		if ep[i] < 0x20 || ep[i] == 0x7f {
			return "", "", false, false
		}
	}
	if strings.Contains(ep, "://") {
		u, err := url.Parse(ep)
		if err != nil || u.User != nil {
			return "", "", false, false
		}
		scheme := strings.ToLower(u.Scheme)
		if (scheme != "http" && scheme != "https") || strings.TrimSpace(u.Host) == "" {
			return "", "", false, false
		}
	}

	protoRaw := strings.ToLower(envOrProcess(getenv, "OTEL_EXPORTER_OTLP_PROTOCOL"))
	var proto sdkotel.OTLPProtocol
	switch protoRaw {
	case "", "grpc":
		proto = sdkotel.OTLPProtocolGRPC
	case "http/protobuf", "http":
		proto = sdkotel.OTLPProtocolHTTP
	default:
		return "", "", false, false
	}
	insecure := strings.EqualFold(envOrProcess(getenv, "OTEL_EXPORTER_OTLP_INSECURE"), "true")
	return ep, proto, insecure, true
}

func fallbackRuntime(
	ctx context.Context,
	stderr io.Writer,
	tc *sdk.TraceContext,
	spanProcessor sdktrace.SpanProcessor,
) (context.Context, *sdkotel.CollectorRuntime) {
	b, _ := telemetrycontract.NewBootstrap(serviceName)
	logger := telemetrycontract.NewLoggerWithWriter(b, serviceComponent, runtimeRole, stderr)
	tracedCtx := sdkotel.ExtractTraceContext(ctx, tc)
	attrs := []attribute.KeyValue{
		attribute.String("service.name", b.ServiceName),
		attribute.String("service.namespace", b.ServiceNamespace),
	}
	if v := manifestVersion(); v != "" {
		attrs = append(attrs, attribute.String("service.version", v))
	}
	res := resource.NewWithAttributes("", attrs...)
	tpOpts := []sdktrace.TracerProviderOption{sdktrace.WithResource(res)}
	if spanProcessor != nil {
		tpOpts = append(tpOpts, sdktrace.WithSpanProcessor(spanProcessor))
	}
	tp := sdktrace.NewTracerProvider(tpOpts...)
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(reader),
	)
	return tracedCtx, &sdkotel.CollectorRuntime{
		Bootstrap:      b,
		Logger:         logger,
		TracerProvider: tp,
		MeterProvider:  mp,
		ManualReader:   reader,
		Propagator:     sdkotel.NewPropagator(),
	}
}

func logBoundedCLIError(ctx context.Context, stderr io.Writer, event, reason string) {
	b, _ := telemetrycontract.NewBootstrap(serviceName)
	logger := telemetrycontract.NewLoggerWithWriter(b, serviceComponent, runtimeRole, stderr)
	logger.ErrorContext(
		ctx,
		"collector invocation rejected",
		slog.String("event", event),
		slog.String("reason", reason),
	)
}

func classifyRequestError(err error) string {
	if err == nil {
		return "invalid_request"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "read request"):
		return "read_failed"
	case strings.Contains(msg, "exceeds"):
		return "request_too_large"
	case strings.Contains(msg, "trailing JSON"):
		return "trailing_json"
	case strings.Contains(msg, "unknown field"):
		return "unknown_field"
	case strings.Contains(msg, "protocol_version"):
		return "unsupported_protocol"
	case strings.Contains(msg, "trace_context"):
		return "invalid_trace_context"
	case strings.Contains(msg, "claim."):
		return "invalid_claim"
	default:
		return "malformed_json"
	}
}
