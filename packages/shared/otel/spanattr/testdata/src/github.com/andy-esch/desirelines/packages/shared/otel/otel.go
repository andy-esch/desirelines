// Stub of the shared otel helpers for analysistest fixtures.
package otel

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func StartSpan(ctx context.Context, t trace.Tracer, name string, attrs ...attribute.KeyValue) (context.Context, func(error)) {
	return ctx, func(error) {}
}

func RecordDuration(ctx context.Context, h any, attrs ...attribute.KeyValue) func(error) {
	return func(error) {}
}
