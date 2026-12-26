package postgres

import (
	"context"
	"log/slog"
	"strings"
	"time"

	sharedotel "github.com/andy-esch/desirelines/packages/shared/otel"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// queryCtxKey is unexported to prevent context-key collisions.
type queryCtxKey struct{}

// queryCtxValue stashes the per-query data we need at TraceQueryEnd.
// Bind arg *values* are intentionally not captured to avoid PII leaks and
// unbounded log cardinality.
type queryCtxValue struct {
	start    time.Time
	sql      string
	argCount int
}

// batchCtxKey stashes per-batch timing and primary-query metadata between
// TraceBatchStart, TraceBatchQuery, and TraceBatchEnd.
type batchCtxKey struct{}

type batchCtxValue struct {
	start    time.Time
	sql      string
	argCount int
	err      error
}

// acquireSpanCtxKey carries the per-acquire span-end callback from
// TraceAcquireStart to TraceAcquireEnd via the context that pgxpool
// threads between them.
type acquireSpanCtxKey struct{}

// pgxTracer combines slow-query logging (for both standalone queries and
// pipelined pgx.Batch reads) with OTel `postgres.session.acquire` span
// emission. Implementing pgx.QueryTracer, pgx.BatchTracer, and
// pgxpool.AcquireTracer on a single struct lets pgx/pgxpool wire all three via
// type assertion.
//
// Bind arg *values* are intentionally not logged or stamped on spans — only
// arg count — to avoid PII leaks and unbounded log/span cardinality.
type pgxTracer struct {
	logger        *slog.Logger
	slowThreshold time.Duration // 0 disables slow-query WARN lines.
	tracer        trace.Tracer  // never nil — falls back to no-op in constructor.
}

// Compile-time interface checks.
var (
	_ pgx.QueryTracer       = (*pgxTracer)(nil)
	_ pgx.BatchTracer       = (*pgxTracer)(nil)
	_ pgxpool.AcquireTracer = (*pgxTracer)(nil)
)

// newPgxTracer constructs a pgxTracer.
//
// slowThreshold > 0 enables slow-query WARN logs at the given threshold.
// tracer != nil enables `postgres.session.acquire` OTel spans on every
// connection-pool checkout. Passing nil for tracer falls back to a no-op tracer.
func newPgxTracer(logger *slog.Logger, slowThreshold time.Duration, tracer trace.Tracer) *pgxTracer {
	if tracer == nil {
		tracer = tracenoop.NewTracerProvider().Tracer("")
	}
	return &pgxTracer{logger: logger, slowThreshold: slowThreshold, tracer: tracer}
}

// TraceQueryStart stashes the start time, templated SQL, and arg count on
// the returned context for TraceQueryEnd to consume.
func (t *pgxTracer) TraceQueryStart(
	ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData,
) context.Context {
	return context.WithValue(ctx, queryCtxKey{}, queryCtxValue{
		start:    time.Now(),
		sql:      data.SQL,
		argCount: len(data.Args),
	})
}

// TraceQueryEnd logs at WARN if the elapsed time meets or exceeds threshold.
func (t *pgxTracer) TraceQueryEnd(
	ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData,
) {
	if t.slowThreshold == 0 {
		return
	}
	v, ok := ctx.Value(queryCtxKey{}).(queryCtxValue)
	if !ok {
		return // start time missing; should never happen
	}
	// Suppress slow-query noise on cleanup rollbacks when the rollback itself
	// succeeded (the failing query already logged its own error/timing).
	if data.Err == nil && strings.EqualFold(strings.TrimSpace(v.sql), "ROLLBACK") {
		return
	}
	t.logIfSlow(ctx, v.start, v.sql, v.argCount, data.Err)
}

// TraceBatchStart starts timing a pipelined pgx.Batch (e.g. a 1-RTT tenant
// transaction: BEGIN READ ONLY + set_config + SELECT + COMMIT).
func (t *pgxTracer) TraceBatchStart(
	ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData,
) context.Context {
	return context.WithValue(ctx, batchCtxKey{}, &batchCtxValue{
		start: time.Now(),
	})
}

// TraceBatchQuery records the primary data query (or failing statement) inside
// the pipelined batch so TraceBatchEnd attributes slow batches to the actual
// SELECT statement rather than BEGIN/COMMIT boilerplate.
//
//nolint:gocritic // pgx.BatchTracer interface requires passing TraceBatchQueryData by value
func (t *pgxTracer) TraceBatchQuery(
	ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData,
) {
	v, ok := ctx.Value(batchCtxKey{}).(*batchCtxValue)
	if !ok {
		return
	}
	if data.Err != nil && v.err == nil {
		v.err = data.Err
		v.sql = data.SQL
		v.argCount = len(data.Args)
		return
	}
	if v.err != nil {
		return // preserve the first failing statement
	}
	if !isTenantBatchBoilerplate(data.SQL) {
		v.sql = data.SQL
		v.argCount = len(data.Args)
	}
}

// TraceBatchEnd logs at WARN if the full pipelined batch exceeded slowThreshold.
func (t *pgxTracer) TraceBatchEnd(
	ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData,
) {
	if t.slowThreshold == 0 {
		return
	}
	v, ok := ctx.Value(batchCtxKey{}).(*batchCtxValue)
	if !ok {
		return
	}
	err := v.err
	if err == nil {
		err = data.Err
	}
	sqlText := v.sql
	if sqlText == "" {
		sqlText = "tenant_batch"
	}
	t.logIfSlow(ctx, v.start, sqlText, v.argCount, err)
}

func (t *pgxTracer) logIfSlow(ctx context.Context, start time.Time, sqlText string, argCount int, err error) {
	elapsed := time.Since(start)
	if elapsed < t.slowThreshold {
		return
	}
	attrs := []any{
		"sql", sqlText,
		"arg_count", argCount,
		"duration_ms", elapsed.Milliseconds(),
	}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
	}
	t.logger.WarnContext(ctx, "slow postgres query", attrs...)
}

func isTenantBatchBoilerplate(sqlText string) bool {
	trimmed := strings.TrimSpace(sqlText)
	return strings.EqualFold(trimmed, "BEGIN READ ONLY") ||
		strings.EqualFold(trimmed, "COMMIT") ||
		strings.HasPrefix(trimmed, "SELECT set_config(")
}

// TraceAcquireStart opens a `postgres.session.acquire` span. Stashes the
// span-end callback on the context so TraceAcquireEnd can close it.
//
// On a warm pool with an idle connection this is sub-millisecond; under
// contention or when pgxpool needs to open a new connection (Neon cold
// compute included), this span captures the wait. Mirrors the
// `postgres.session.acquire` span emitted by stravapipe's
// SqlAlchemyUnitOfWork on the writer side.
func (t *pgxTracer) TraceAcquireStart(
	ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData,
) context.Context {
	ctx, spanDone := sharedotel.StartSpan(ctx, t.tracer, "postgres.session.acquire",
		semconv.DBSystemNamePostgreSQL,
		semconv.DBNamespace(dbName),
	)
	return context.WithValue(ctx, acquireSpanCtxKey{}, spanDone)
}

// TraceAcquireEnd closes the acquire span. The error (if any) is passed
// to spanDone so the span records ERROR status on connection failures.
func (t *pgxTracer) TraceAcquireEnd(
	ctx context.Context, _ *pgxpool.Pool, data pgxpool.TraceAcquireEndData,
) {
	spanDone, ok := ctx.Value(acquireSpanCtxKey{}).(func(error))
	if !ok {
		return // start callback missing; should never happen
	}
	spanDone(data.Err)
}
