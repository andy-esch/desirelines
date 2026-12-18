// Stub of go.opentelemetry.io/otel/metric for analysistest fixtures.
package metric

import "go.opentelemetry.io/otel/attribute"

type MeasurementOption interface{ isOption() }

type option struct{}

func (option) isOption() {}

func WithAttributes(attrs ...attribute.KeyValue) MeasurementOption { return option{} }
