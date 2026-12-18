package firestore

import (
	"context"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/andy-esch/desirelines/packages/shared/otel"
)

// TestObserveNamesTheSpanAttributes pins the token store span's attribute
// names: OpenTelemetry's stable db.system.name, and the athlete ID under the
// name the Strava client's spans use.
func TestObserveNamesTheSpanAttributes(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	histogram, err := otel.NoopProviders().Meter.Float64Histogram("test")
	if err != nil {
		t.Fatal(err)
	}
	// observe never touches the client, so a nil one is enough.
	store := NewTokenStore(nil, histogram, tp.Tracer("test"))

	_, done := store.observe(context.Background(), "get_tokens", 123)
	done(nil)

	spans := sr.Ended()
	if len(spans) != 1 || spans[0].Name() != "firestore.get_tokens" {
		t.Fatalf("got %d ended spans, want one named firestore.get_tokens", len(spans))
	}
	got := map[string]string{}
	for _, kv := range spans[0].Attributes() {
		got[string(kv.Key)] = kv.Value.String()
	}
	want := map[string]string{"db.system.name": "firestore", "desirelines.athlete_id": "123"}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("attribute %q = %q, want %q", key, got[key], value)
		}
	}
}
