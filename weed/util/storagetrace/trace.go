// Package storagetrace observes storage operations belonging to an incoming W3C trace.
package storagetrace

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/felixge/httpsnoop"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

var carrier propagation.TraceContext
var enabled bool

type storageRoots struct{ sdktrace.Sampler }

func (s storageRoots) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	if p.Kind != trace.SpanKindServer {
		return sdktrace.SamplingResult{Decision: sdktrace.Drop}
	}
	for _, a := range p.Attributes {
		if a.Key == "seaweedfs.outcome_only" && a.Value.AsBool() {
			return sdktrace.SamplingResult{Decision: sdktrace.RecordAndSample}
		}
	}
	return s.Sampler.ShouldSample(p)
}

// Init runs before any servers or clients are constructed. With no configured
// collector, SeaweedFS retains its usual transports and request paths.
func Init() (func(), error) {
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" && os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") == "" {
		return func() {}, nil
	}
	exp, err := otlptracegrpc.New(context.Background())
	if err != nil {
		return nil, err
	}
	ratio := 0.01
	if value := os.Getenv("SEAWEEDFS_TRACE_RATIO"); value != "" {
		if v, err := strconv.ParseFloat(value, 64); err == nil && v >= 0 && v <= 1 {
			ratio = v
		}
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(resource.Default()), sdktrace.WithSampler(sdktrace.ParentBased(storageRoots{sdktrace.TraceIDRatioBased(ratio)})))
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(carrier)
	enabled = true
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = provider.Shutdown(ctx)
	}, nil
}

func Enabled() bool { return enabled }

func Handler(name string, next http.Handler) http.Handler {
	if !enabled {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := carrier.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		if r.URL.Path == "/healthz" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		tracer := otel.Tracer("seaweedfs.storage")
		method := attribute.String("http.request.method", r.Method)
		child, span := tracer.Start(ctx, name, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(method))
		defer func() { span.End() }()
		m := httpsnoop.CaptureMetrics(next, w, r.WithContext(child))
		// Head sampling cannot recover downstream spans after a slow or failed
		// response. Record a separate duration span linked to the original ID.
		if !span.IsRecording() && (m.Code >= 500 || m.Duration >= time.Second) {
			previous := span.SpanContext()
			span.End()
			_, span = tracer.Start(ctx, name, trace.WithNewRoot(), trace.WithTimestamp(start),
				trace.WithSpanKind(trace.SpanKindServer), trace.WithLinks(trace.Link{SpanContext: previous}),
				trace.WithAttributes(method, attribute.Bool("seaweedfs.outcome_only", true)))
		}
		span.SetAttributes(attribute.Int("http.response.status_code", m.Code))
		if m.Code >= 500 {
			span.SetStatus(codes.Error, http.StatusText(m.Code))
		}
	})
}

// Inject carries the current operation through internal HTTP calls, including replica uploads.
func Inject(r *http.Request) {
	if enabled && trace.SpanContextFromContext(r.Context()).IsValid() {
		carrier.Inject(r.Context(), propagation.HeaderCarrier(r.Header))
	}
}

// VolumeOperation records one local call. The volume and process identity allow
// analysis to look up the backing device independently of the replication policy.
func VolumeOperation(ctx context.Context, name string, volume uint32) trace.Span {
	_, span := otel.Tracer("seaweedfs.storage").Start(ctx, name, trace.WithAttributes(attribute.Int64("seaweedfs.volume.id", int64(volume))))
	return span
}
