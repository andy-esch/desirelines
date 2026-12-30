package postgres

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// NewTestActivityRepository creates a repository backed by a caller-managed
// pgx.Tx (each repository operation runs inside a nested savepoint with
// transaction-local tenant context). Exported for postgres_test integration tests.
var NewTestActivityRepository = newActivityRepositoryFromTx

// CapturedQuery holds the exact SQL and bind arguments issued by an
// ActivityRepository method during integration plan verification.
type CapturedQuery struct {
	UserID string
	SQL    string
	Args   []any
}

type capturingBackend struct {
	inner   tenantBackend
	queries []CapturedQuery
}

func (b *capturingBackend) queryTenant(
	ctx context.Context,
	logger *slog.Logger,
	userID string,
	sql string,
	args []any,
	scan func(rows pgx.Rows) error,
) error {
	argsCopy := append([]any(nil), args...)
	b.queries = append(b.queries, CapturedQuery{
		UserID: userID,
		SQL:    sql,
		Args:   argsCopy,
	})
	return b.inner.queryTenant(ctx, logger, userID, sql, args, scan)
}

func (b *capturingBackend) ping(ctx context.Context) error { return b.inner.ping(ctx) }
func (b *capturingBackend) close() error                   { return b.inner.close() }

// NewCapturingPoolRepository returns an ActivityRepository backed by the real
// production poolBackend together with a function returning every SQL statement
// and bind-argument slice executed through queryTenantRows. Used by integration
// tests to EXPLAIN the exact production queries without hand-copying SQL.
func NewCapturingPoolRepository(pool *Pool) (*ActivityRepository, func() []CapturedQuery) {
	cb := &capturingBackend{inner: &poolBackend{pool: pool}}
	var logger *slog.Logger
	if pool != nil {
		logger = pool.logger
	}
	repo := &ActivityRepository{
		backend: cb,
		tracer:  tracenoop.NewTracerProvider().Tracer(""),
		logger:  logger,
	}
	return repo, func() []CapturedQuery {
		out := make([]CapturedQuery, len(cb.queries))
		copy(out, cb.queries)
		return out
	}
}

// ExecTenantProbeForTest invokes queryTenantRows directly on repo so
// integration tests can exercise SQL error, context cancellation, and panic
// unwinding through the real 1-RTT poolBackend on a 1-connection pool.
func ExecTenantProbeForTest(
	ctx context.Context,
	repo *ActivityRepository,
	userID string,
	sql string,
	args []any,
	onRow func() error,
) error {
	return repo.queryTenantRows(ctx, userID, "test_probe", sql, args, func(rows rowScanner) error {
		for rows.Next() {
			if onRow != nil {
				if err := onRow(); err != nil {
					return err
				}
			}
		}
		return rows.Err()
	})
}

// unscopedPoolBackend executes reads inside BEGIN READ ONLY ... COMMIT without
// calling set_config('app.current_user_id', ...). Test-only: simulates a
// gateway regression that omits tenant context against a real RLS database.
type unscopedPoolBackend struct {
	pool *Pool
}

func (b *unscopedPoolBackend) queryTenant(
	ctx context.Context,
	_ *slog.Logger,
	_ string,
	sql string,
	args []any,
	scan func(rows pgx.Rows) error,
) error {
	tx, err := b.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("begin unscoped test tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // read-only test tx

	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("query unscoped test tx: %w", err)
	}
	scanErr := func() error {
		defer rows.Close()
		return scan(rows)
	}()
	if scanErr != nil {
		return scanErr
	}
	if commitErr := tx.Commit(ctx); commitErr != nil {
		return fmt.Errorf("commit unscoped test tx: %w", commitErr)
	}
	return nil
}

func (b *unscopedPoolBackend) ping(ctx context.Context) error {
	if err := b.pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping unscoped test pool: %w", err)
	}
	return nil
}
func (b *unscopedPoolBackend) close() error { b.pool.Close(); return nil }

// NewUnscopedPoolRepositoryForTest returns an ActivityRepository backed by a
// test-only backend that intentionally omits set_config('app.current_user_id'),
// proving that the /api/ready tenant canary detects silent empty reads under
// active PostgreSQL RLS.
func NewUnscopedPoolRepositoryForTest(pool *Pool) *ActivityRepository {
	var logger *slog.Logger
	if pool != nil {
		logger = pool.logger
	}
	return &ActivityRepository{
		backend: &unscopedPoolBackend{pool: pool},
		tracer:  tracenoop.NewTracerProvider().Tracer(""),
		logger:  logger,
	}
}
