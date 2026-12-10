// Package storagetrace observes storage operations belonging to an incoming W3C trace.
package storagetrace

import (
	"context"
	"net/http"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

var carrier propagation.TraceContext
var enabled bool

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
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(resource.Default()), sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.NeverSample())))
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
		if !trace.SpanContextFromContext(ctx).IsSampled() {
			next.ServeHTTP(w, r)
			return
		}
		ctx, span := otel.Tracer("seaweedfs.storage").Start(ctx, name, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attribute.String("http.request.method", r.Method)))
		defer span.End()
		next.ServeHTTP(w, r.WithContext(ctx))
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
