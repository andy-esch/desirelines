// Stub of go.opentelemetry.io/otel/trace for analysistest fixtures.
package trace

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
)

type SpanStartEventOption interface{ isOption() }

type option struct{}

func (option) isOption() {}

func WithAttributes(attrs ...attribute.KeyValue) SpanStartEventOption { return option{} }

type Span interface {
	SetAttributes(kv ...attribute.KeyValue)
	AddEvent(name string, opts ...SpanStartEventOption)
	RecordError(err error, opts ...SpanStartEventOption)
}

type Tracer interface {
	Start(ctx context.Context, name string, opts ...SpanStartEventOption) (context.Context, Span)
}

func SpanFromContext(ctx context.Context) Span { return nil }
