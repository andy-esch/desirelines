// Bare keys in every place a span attribute can be set.
package flagged

import (
	"context"

	sharedotel "github.com/andy-esch/desirelines/packages/shared/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const ownerKey = "owner_id"

// An option built outside a function is still a span-start option.
var pkgOption = trace.WithAttributes(attribute.String("pkg_level", "v")) // want `span attribute "pkg_level" needs`

func setAttributes(span trace.Span) {
	span.SetAttributes(
		attribute.Int64("owner_id", 1),           // want `span attribute "owner_id" needs the desirelines. prefix`
		attribute.Bool("strava.exhausted", true), // want `span attribute "strava.exhausted" needs`
	)
}

func viaConstant(ctx context.Context) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int64(ownerKey, 1)) // want `span attribute "owner_id" needs`
}

func keyMethod(span trace.Span) {
	span.SetAttributes(attribute.Key("request_id").String("r")) // want `span attribute "request_id" needs`
}

func startOption(ctx context.Context, t trace.Tracer) {
	t.Start(ctx, "op", trace.WithAttributes(attribute.String("cache.name", "x"))) // want `span attribute "cache.name" needs`
}

func sharedHelper(ctx context.Context, t trace.Tracer) {
	_, done := sharedotel.StartSpan(ctx, t, "op",
		attribute.String("db.system.name", "postgresql"),
		attribute.Int("limit", 50), // want `span attribute "limit" needs`
	)
	done(nil)
}
