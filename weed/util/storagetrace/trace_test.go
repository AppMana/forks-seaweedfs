package storagetrace

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestReplicaUsesIncomingTrace(t *testing.T) {
	original := otel.GetTracerProvider()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	enabled = true
	defer func() { enabled = false; otel.SetTracerProvider(original); _ = provider.Shutdown(context.Background()) }()
	replica := Handler("seaweedfs.volume", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		span := VolumeOperation(r.Context(), "seaweedfs.volume.write", 42)
		span.End()
		w.WriteHeader(http.StatusCreated)
	}))
	s3 := Handler("seaweedfs.s3", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := httptest.NewRequest("POST", "/chunk", nil).WithContext(r.Context())
		Inject(req)
		replica.ServeHTTP(w, req)
	}))
	ctx, root := provider.Tracer("fixture").Start(context.Background(), "registry.s3.request")
	req := httptest.NewRequest("PUT", "/bucket/secret-key?do-not-export", nil)
	carrier.Inject(ctx, propagation.HeaderCarrier(req.Header))
	resp := httptest.NewRecorder()
	s3.ServeHTTP(resp, req)
	root.End()
	spans := recorder.Ended()
	if resp.Code != 201 || len(spans) != 4 {
		t.Fatalf("status %d, spans %d", resp.Code, len(spans))
	}
	for i, s := range spans[:3] {
		if s.Parent().SpanID() != spans[i+1].SpanContext().SpanID() || s.SpanContext().TraceID() != trace.SpanContextFromContext(ctx).TraceID() {
			t.Fatalf("unlinked %s", s.Name())
		}
	}
}
