// Test files may set any attribute, so the analyzer skips them: a
// diagnostic here would fail the test, which has no want directive.
package skipped_test_file

import (
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func helper(span trace.Span) {
	span.SetAttributes(attribute.String("bare", "v"))
}
