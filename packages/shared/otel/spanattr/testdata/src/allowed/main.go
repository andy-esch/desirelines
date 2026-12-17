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
		attribute.String("db.system", "postgresql"),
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

// Attributes that never reach a span are not checked.
func unused() attribute.KeyValue {
	return attribute.String("anything", "v")
}
