// Attributes collected in a local slice before reaching the span.
package local_slices

import (
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func literalAndAppend(span trace.Span, activity bool) {
	attrs := []attribute.KeyValue{
		attribute.Int64("desirelines.athlete_id", 1),
		attribute.Int64("owner_id", 1), // want `span attribute "owner_id" needs`
	}
	if activity {
		attrs = append(attrs,
			attribute.Int64("desirelines.external_id", 2),
			attribute.String("source", "strava"), // want `span attribute "source" needs`
		)
	}
	span.SetAttributes(attrs...)
}

func varDecl(span trace.Span) {
	var attrs = []attribute.KeyValue{attribute.String("year", "2026")} // want `span attribute "year" needs`
	span.SetAttributes(attrs...)
}

// A slice fed to an event, not a span, is not checked.
func eventSlice(span trace.Span) {
	attrs := []attribute.KeyValue{attribute.Int("attempt", 1)}
	span.AddEvent("retry", trace.WithAttributes(attrs...))
}
