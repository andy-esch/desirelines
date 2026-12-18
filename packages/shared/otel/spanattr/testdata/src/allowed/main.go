// Keys and call sites the analyzer must accept.
package allowed

import (
	"context"
	"errors"

	sharedotel "github.com/andy-esch/desirelines/packages/shared/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const prefix = "desirelines."

func prefixed(span trace.Span) {
	span.SetAttributes(
		attribute.Int64("desirelines.athlete_id", 1),
		attribute.String("db.system.name", "postgresql"),
		attribute.String("http.route", "/x"),
		attribute.String("enduser.id", "u"),
		attribute.String("messaging.message.id", "m"),
	)
}

// A key built at run time is not checked.
func dynamicKey(span trace.Span, alias string) {
	span.SetAttributes(attribute.String(prefix+alias, "v"))
}

// Metric labels stay bare.
func metricLabels(ctx context.Context, h any) {
	_ = metric.WithAttributes(attribute.String("operation", "list"))
	done := sharedotel.RecordDuration(ctx, h, attribute.String("operation", "list"))
	done(nil)
}

// Event attributes stay bare.
func eventAttributes(span trace.Span) {
	span.AddEvent("strava.retry", trace.WithAttributes(attribute.Int("attempt", 1)))
	span.RecordError(errors.New("x"), trace.WithAttributes(attribute.String("detail", "d")))
}

// StartSpan with no attributes.
func noAttributes(ctx context.Context, t trace.Tracer) {
	_, done := sharedotel.StartSpan(ctx, t, "op")
	done(nil)
}

// A key set inside a helper isn't followed into the helper.
func viaHelper(span trace.Span) {
	span.SetAttributes(ownerAttr(1))
}

func ownerAttr(id int64) attribute.KeyValue {
	return attribute.Int64("owner_id", id)
}

// Attributes that never reach a span are not checked.
func unused() attribute.KeyValue {
	return attribute.String("anything", "v")
}
