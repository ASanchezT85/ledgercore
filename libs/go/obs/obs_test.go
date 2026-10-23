// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package obs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestSetupNoEndpointIsNoop(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	shutdown, err := Setup(context.Background(), "test")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	shutdown()
}

func TestSetupWithEndpointShutsDownWithinTimeout(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	shutdown, err := Setup(context.Background(), "test")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	done := make(chan struct{})
	go func() { shutdown(); close(done) }()
	select {
	case <-done:
	case <-time.After(shutdownTimeout + 5*time.Second):
		t.Fatal("shutdown did not complete within its timeout")
	}
}

func TestHTTPServesInnerHandler(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("pong")) })
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	h := HTTP(mux, "test")

	for path, want := range map[string]string{"/ping": "pong", "/healthz": "ok"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Fatalf("%s: got %d %q", path, rec.Code, rec.Body.String())
		}
	}
}

// A middleware that clones the request (like httpx.RequestID) used to hide
// the mux's r.Pattern from the span. Route must carry it back.
func TestHTTPNamesSpanAfterMatchedPatternThroughCloningMiddleware(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/things/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	var h http.Handler = Route(mux)
	inner := h
	h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // cloning middleware
		inner.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), struct{}{}, "x")))
	})
	h = HTTP(h, "test")

	for _, path := range []string{"/v1/things/42", "/healthz", "/v1/unknown"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}

	spans := rec.Ended()
	if len(spans) != 2 { // /healthz is filtered
		t.Fatalf("got %d spans, want 2", len(spans))
	}
	if got, want := spans[0].Name(), "GET /v1/things/{id}"; got != want {
		t.Fatalf("span name = %q, want %q", got, want)
	}
	var route string
	for _, a := range spans[0].Attributes() {
		if a.Key == "http.route" {
			route = a.Value.AsString()
		}
	}
	if route != "/v1/things/{id}" {
		t.Fatalf("http.route = %q", route)
	}
	if got := spans[1].Name(); got != "GET" { // unmatched: no pattern, low-cardinality fallback
		t.Fatalf("unmatched span name = %q, want GET", got)
	}
}
