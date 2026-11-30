// Package otelx sets up OpenTelemetry tracing exported to Langfuse's OTLP
// endpoint (DESIGN §18, docs/06). One call in each main; spans from adk-go
// (which uses the global tracer provider) and from our HTTP middleware /
// clients all land in the same trace via W3C traceparent.
package otelx

import (
	"context"
	"encoding/base64"
	"net/http"
	"os"
	"regexp"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
)

// Setup configures the global tracer provider and propagator.
//
//	OTEL_EXPORTER_OTLP_ENDPOINT  base URL, e.g. http://langfuse-web:3000/api/public/otel (empty → no export)
//	LANGFUSE_PUBLIC_KEY / LANGFUSE_SECRET_KEY  → Authorization: Basic
//	OTEL_SERVICE_NAME overrides service.
//
// Export is best-effort: a Langfuse outage never fails a request (DESIGN §13).
func Setup(ctx context.Context, service, version string) (shutdown func(context.Context) error, err error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if endpoint == "" {
		return func(context.Context) error { return nil }, nil
	}
	if s := os.Getenv("OTEL_SERVICE_NAME"); s != "" {
		service = s
	}
	opts := []otlptracehttp.Option{otlptracehttp.WithEndpointURL(endpoint + "/v1/traces"), otlptracehttp.WithTimeout(10 * time.Second)}
	if pk, sk := os.Getenv("LANGFUSE_PUBLIC_KEY"), os.Getenv("LANGFUSE_SECRET_KEY"); pk != "" {
		opts = append(opts, otlptracehttp.WithHeaders(map[string]string{
			"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(pk+":"+sk)),
		}))
	}
	exp, err := otlptracehttp.New(ctx, opts...)
	if err != nil {
		return nil, err
	}
	res, _ := resource.Merge(resource.Default(), resource.NewWithAttributes(semconv.SchemaURL,
		semconv.ServiceName(service), semconv.ServiceVersion(version), attribute.String("deployment.environment", os.Getenv("ENV"))))
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp, sdktrace.WithBatchTimeout(2*time.Second)),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)
	provider = tp
	return tp.Shutdown, nil
}

var provider *sdktrace.TracerProvider

// Provider returns the configured SDK provider (nil when export is off), for
// libraries that want it handed over explicitly (adk-go telemetry).
func Provider() *sdktrace.TracerProvider { return provider }

var idSeg = regexp.MustCompile(`/[0-9a-fA-F-]{20,}`)

// Middleware wraps an HTTP handler with server spans named "METHOD /path"
// with ids collapsed, and extracts incoming traceparent.
func Middleware(service string, h http.Handler) http.Handler {
	return otelhttp.NewHandler(h, service, otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
		return r.Method + " " + idSeg.ReplaceAllString(r.URL.Path, "/:id")
	}))
}

// Transport returns an http.RoundTripper that injects traceparent and
// records client spans.
func Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return otelhttp.NewTransport(base)
}

// TraceID returns the current trace id or "" (for audit.trace_id).
func TraceID(ctx context.Context) string {
	if sc := trace.SpanContextFromContext(ctx); sc.HasTraceID() {
		return sc.TraceID().String()
	}
	return ""
}

// Tracer is the shared tracer for hand-made spans.
func Tracer() trace.Tracer { return otel.Tracer("agent-platform") }
