// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Package obs centralizes observability bootstrap for all services.
//
// Telemetry is strictly opt-in: unless OTEL_EXPORTER_OTLP_ENDPOINT is set,
// Setup is a pure no-op and no exporter, goroutine or connection is started.
// When set, traces and metrics are exported over OTLP/HTTP; the standard
// OTEL_* environment variables (headers, protocol tuning, sampler, resource
// attributes) are honoured by the SDK and exporters.
package obs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// shutdownTimeout bounds the final flush of both providers.
const shutdownTimeout = 5 * time.Second

// Setup initializes observability for a service and returns a shutdown
// function that must be deferred by the caller.
//
//   - OTEL_EXPORTER_OTLP_ENDPOINT unset/empty: returns a no-op shutdown.
//   - OTEL_EXPORTER_OTLP_ENDPOINT set: installs global trace and meter
//     providers (OTLP/HTTP exporters, periodic metric reader), the W3C
//     tracecontext+baggage propagator, and a resource with
//     service.name = serviceName plus OTEL_RESOURCE_ATTRIBUTES.
//
// Exporters connect lazily, so an unreachable collector never fails Setup;
// export errors are reported by the SDK and dropped.
func Setup(ctx context.Context, serviceName string) (func(), error) {
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if endpoint == "" {
		return func() {}, nil
	}

	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
		resource.WithAttributes(attribute.String("service.name", serviceName)),
	)
	if err != nil {
		return nil, fmt.Errorf("obs: build resource: %w", err)
	}

	traceExp, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("obs: trace exporter: %w", err)
	}
	metricExp, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("obs: metric exporter: %w", err)
	}

	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(traceExp), sdktrace.WithResource(res))
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExp)),
		sdkmetric.WithResource(res),
	)
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))

	slog.Info("opentelemetry enabled", "service", serviceName, "endpoint", endpoint)

	return func() {
		sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := errors.Join(tp.Shutdown(sctx), mp.Shutdown(sctx)); err != nil {
			slog.Warn("opentelemetry shutdown", "service", serviceName, "error", err)
		}
	}, nil
}

// routeKey carries the *string that Route fills with the matched pattern.
type routeKey struct{}

// HTTP wraps h with OpenTelemetry server instrumentation (spans and the
// standard http.server.* metrics). /healthz and /readyz are not traced. With
// no providers installed (Setup was a no-op) the global providers are no-ops,
// so the wrapper costs almost nothing.
//
// The span starts as "METHOD" because the mux has not run yet; once h returns
// it is renamed "METHOD /pattern" (low cardinality) and tagged http.route,
// using the pattern recorded by Route. Wrap the innermost ServeMux with Route:
// middlewares between HTTP and the mux clone the request, so r.Pattern set by
// the mux never reaches the request seen here.
func HTTP(h http.Handler, serviceName string) http.Handler {
	named := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var route string
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), routeKey{}, &route)))
		if route != "" { // already "METHOD /path" in Go 1.22+ muxes
			span := trace.SpanFromContext(r.Context())
			span.SetName(route)
			span.SetAttributes(attribute.String("http.route", routePath(route)))
		}
	})
	return otelhttp.NewHandler(named, serviceName,
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method }),
		otelhttp.WithFilter(func(r *http.Request) bool {
			return r.URL.Path != "/healthz" && r.URL.Path != "/readyz"
		}),
	)
}

// Route wraps a ServeMux so HTTP can name the span after the matched pattern.
// It must wrap the mux directly (no middleware in between): the mux sets
// r.Pattern on the request it receives, and Route reads it afterwards.
func Route(mux http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r)
		if p, ok := r.Context().Value(routeKey{}).(*string); ok && r.Pattern != "" {
			*p = r.Pattern
		}
	})
}

// routePath drops the "METHOD " prefix of a ServeMux pattern (the mux used
// here has no host patterns).
func routePath(pattern string) string {
	_, path, ok := strings.Cut(pattern, " ")
	if !ok {
		return pattern
	}
	return path
}
