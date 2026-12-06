package main

import (
	"context"
	"strings"
	"testing"

	"github.com/andy-esch/desirelines/packages/apigateway/config"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

func TestInitDependencies_FailsBootWithoutAuth(t *testing.T) {
	// Local dev without the Firebase Auth emulator has no way to authenticate
	// requests, so boot must stop here rather than serve without auth. The
	// check runs before the database pool, so no Postgres is needed.
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "")
	cfg := &config.Config{
		Environment:    config.EnvLocal,
		AllowedOrigins: []string{"http://localhost:5173"},
	}

	deps, err := initDependencies(context.Background(), cfg, gcplog.NewNoOpLogger(),
		metricnoop.NewMeterProvider().Meter("test"), tracenoop.NewTracerProvider().Tracer("test"))

	if err == nil || !strings.Contains(err.Error(), "no authentication configured") {
		t.Fatalf("initDependencies() error = %v, want no-authentication refusal", err)
	}
	if deps != nil {
		t.Errorf("initDependencies() returned dependencies alongside the error")
	}
}
