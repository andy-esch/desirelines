package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// setTenantConfigBaseSQL binds the authenticated server-side tenant ID into
	// the current transaction only (is_local = true). Transaction-local scope is
	// mandatory under Neon's PgBouncer transaction pooling so no tenant state
	// can survive commit, rollback, or connection reuse across requests.
	setTenantConfigBaseSQL = "SELECT set_config('app.current_user_id', $1, true)"

	// maxTenantIDRunes matches Firebase Auth's 128-character UID limit and the
	// CHECK (char_length(user_id) BETWEEN 1 AND 128) constraint on
	// activity_deletion_fences and activity_connection_generations.
	// (activities.user_id is VARCHAR(255) for historical compatibility.)
	maxTenantIDRunes = 128

	// rollbackTimeout bounds deferred transaction cleanup after a canceled or
	// timed-out request. Kept at 2s so a failed rollback cannot push a 30s
	// handler past WriteTimeout or consume Cloud Run's 5s shutdown drain budget.
	rollbackTimeout = 2 * time.Second

	// pgErrInsufficientPrivilege is PostgreSQL SQLSTATE 42501, raised on
	// permission denials including RLS policy violations or SET row_security = off.
	pgErrInsufficientPrivilege = "42501"
	// pgErrQueryCanceled is PostgreSQL SQLSTATE 57014, raised on statement_timeout
	// or client-initiated query cancellation.
	pgErrQueryCanceled = "57014"

	// tenantRLSErrorLogEvent is the structured slog "event" field matched by
	// google_logging_metric.postgres_tenant_rls_errors in
	// terraform/modules/desirelines/monitoring.tf. Update both in lockstep.
	tenantRLSErrorLogEvent       = "postgres_tenant_rls_error"
	tenantRLSReasonInvalidCtx    = "invalid_tenant_context"
	tenantRLSReasonSetCtxFailed  = "set_tenant_context_failed"
	tenantRLSReasonPostgres42501 = "postgres_42501"
)

// ErrInvalidTenantID is returned when a repository call receives an empty,
// malformed, or oversized tenant identifier. It fails closed before opening a
// database transaction.
var (
	ErrInvalidTenantID  = errors.New("invalid tenant ID")
	errSetTenantContext = errors.New("set tenant context")
)

// tenantBackend is the narrow transaction-capable database boundary owned by
// ActivityRepository. Keeping all tenant-scoped SQL behind queryTenant ensures
// no raw pool field exists on the repository and every read runs inside an
// explicit transaction with app.current_user_id set locally.
type tenantBackend interface {
	// queryTenant executes a single parameterized SELECT inside a tenant-scoped
	// read transaction and invokes scan before closing/committing the transaction.
	queryTenant(
		ctx context.Context,
		logger *slog.Logger,
		userID string,
		sql string,
		args []any,
		scan func(rows pgx.Rows) error,
	) error
	ping(ctx context.Context) error
	close() error
}

// buildSetConfigQuery constructs a single SELECT set_config(...) statement
// setting app.current_user_id and any positive server-side timeout GUCs
// transaction-locally (is_local = true). Folding timeouts into the same
// statement costs zero extra round trips and guarantees enforcement under
// PgBouncer transaction mode, where startup RuntimeParams are not guaranteed to
// survive pooled backend switches.
func buildSetConfigQuery(userID string, statementTimeoutMs, idleInTxnTimeoutMs int32) (string, []any) {
	calls := make([]string, 0, 3)
	args := make([]any, 0, 3)

	calls = append(calls, "set_config('app.current_user_id', $1, true)")
	args = append(args, userID)

	if statementTimeoutMs > 0 {
		args = append(args, strconv.Itoa(int(statementTimeoutMs)))
		calls = append(calls, fmt.Sprintf("set_config('statement_timeout', $%d, true)", len(args)))
	}
	if idleInTxnTimeoutMs > 0 {
		args = append(args, strconv.Itoa(int(idleInTxnTimeoutMs)))
		calls = append(calls, fmt.Sprintf("set_config('idle_in_transaction_session_timeout', $%d, true)", len(args)))
	}

	return "SELECT " + strings.Join(calls, ", "), args
}

// poolBackend executes production reads as a single 1-RTT pipelined pgx.Batch:
//
//	BEGIN READ ONLY -> SELECT set_config(...) -> <SELECT query> -> COMMIT
//
// On warm connections (QueryExecModeCacheDescribe), all four statements travel
// in a single network round trip. On query failure, PostgreSQL ignores the
// pipelined COMMIT and returns TxStatus='E'; the defer issues a bounded
// ROLLBACK to keep the pooled connection warm and clean.
type poolBackend struct {
	pool *Pool
}

func releaseTenantConn(ctx context.Context, logger *slog.Logger, conn *pgxpool.Conn, br pgx.BatchResults) {
	if br != nil {
		// Drains/closes any remaining pipelined responses so PgConn().TxStatus()
		// reflects the final server transaction state.
		if closeErr := br.Close(); closeErr != nil && ctx.Err() == nil {
			logger.DebugContext(ctx, "batch close returned error during cleanup", "error", closeErr)
		}
	}
	if !conn.Conn().IsClosed() && conn.Conn().PgConn().TxStatus() != 'I' {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		if _, rbErr := conn.Exec(rbCtx, "ROLLBACK"); rbErr != nil && ctx.Err() == nil && !conn.Conn().IsClosed() {
			logger.WarnContext(ctx, "failed to rollback tenant transaction", "error", rbErr)
		}
	}
	conn.Release()
}

// scanTenantRows runs scan, closes rows, then checks rows.Err(). pgx ends
// iteration early on a mid-stream error, so a scan that skips the check would
// otherwise return partial results as success.
func scanTenantRows(rows pgx.Rows, scan func(rows pgx.Rows) error) error {
	defer rows.Close()
	if err := scan(rows); err != nil {
		return err
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read tenant rows: %w", err)
	}
	return nil
}

func (b *poolBackend) queryTenant(
	ctx context.Context,
	logger *slog.Logger,
	userID string,
	sql string,
	args []any,
	scan func(rows pgx.Rows) error,
) error {
	if b.pool == nil || b.pool.Pool == nil {
		return errors.New("postgres pool is nil")
	}

	conn, err := b.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire tenant connection: %w", err)
	}

	var br pgx.BatchResults
	defer func() { releaseTenantConn(ctx, logger, conn, br) }()

	setCfgSQL, setCfgArgs := buildSetConfigQuery(
		userID,
		b.pool.statementTimeoutMs,
		b.pool.idleInTxnTimeoutMs,
	)

	var batch pgx.Batch
	batch.Queue("BEGIN READ ONLY")
	batch.Queue(setCfgSQL, setCfgArgs...)
	batch.Queue(sql, args...)
	batch.Queue("COMMIT")

	br = conn.SendBatch(ctx, &batch)

	if _, err = br.Exec(); err != nil {
		return fmt.Errorf("begin tenant transaction: %w", err)
	}
	if _, err = br.Exec(); err != nil {
		return fmt.Errorf("%w: %w", errSetTenantContext, err)
	}

	rows, err := br.Query()
	if err != nil {
		return fmt.Errorf("execute tenant query: %w", err)
	}
	if scanErr := scanTenantRows(rows, scan); scanErr != nil {
		return scanErr
	}

	// If the caller canceled right after scanning finished, let the defer
	// handle cleanup instead of sending a canceled Commit read.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("tenant transaction canceled before commit: %w", ctxErr)
	}
	if _, err = br.Exec(); err != nil {
		return fmt.Errorf("commit tenant transaction: %w", err)
	}

	// Close explicitly before defer so a clean commit surfaces any protocol error.
	closeErr := br.Close()
	br = nil
	if closeErr != nil {
		return fmt.Errorf("close tenant batch: %w", closeErr)
	}
	return nil
}

func (b *poolBackend) ping(ctx context.Context) error {
	if b.pool == nil || b.pool.Pool == nil {
		return errors.New("postgres pool is nil")
	}
	if err := b.pool.Ping(ctx); err != nil {
		return fmt.Errorf("pool ping: %w", err)
	}
	return nil
}

func (b *poolBackend) close() error {
	if b.pool != nil && b.pool.Pool != nil {
		b.pool.Close()
	}
	return nil
}

// pgxTxBackend executes reads inside nested SAVEPOINTs of a caller-owned
// transaction (used by integration tests for outer rollback isolation).
type pgxTxBackend struct {
	tx pgx.Tx
}

func (b *pgxTxBackend) queryTenant(
	ctx context.Context,
	logger *slog.Logger,
	userID string,
	sql string,
	args []any,
	scan func(rows pgx.Rows) error,
) error {
	if b.tx == nil {
		return errors.New("postgres transaction is nil")
	}
	subTx, err := b.tx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tenant savepoint: %w", err)
	}

	rolledBack := false
	defer func() {
		if rolledBack {
			return
		}
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		if rbErr := subTx.Rollback(rbCtx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			logger.WarnContext(ctx, "failed to rollback tenant savepoint", "error", rbErr)
		}
	}()

	if _, err = subTx.Exec(ctx, setTenantConfigBaseSQL, userID); err != nil {
		return fmt.Errorf("%w: %w", errSetTenantContext, err)
	}

	rows, err := subTx.Query(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("execute tenant query: %w", err)
	}
	if scanErr := scanTenantRows(rows, scan); scanErr != nil {
		return scanErr
	}

	// Explicitly roll back the read-only savepoint so SET LOCAL app.current_user_id
	// reverts cleanly to the enclosing test transaction, surfacing any rollback error.
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	rolledBack = true
	if rbErr := subTx.Rollback(rbCtx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
		return fmt.Errorf("rollback tenant savepoint: %w", rbErr)
	}
	return nil
}

func (b *pgxTxBackend) ping(ctx context.Context) error {
	if b.tx == nil {
		return errors.New("postgres transaction is nil")
	}
	if _, err := b.tx.Exec(ctx, "SELECT 1"); err != nil {
		return fmt.Errorf("tx ping exec: %w", err)
	}
	return nil
}

func (b *pgxTxBackend) close() error {
	return nil
}

// validateTenantID enforces server-side tenant ID hygiene before touching
// PostgreSQL. Rejects empty, whitespace-padded, control-character, invalid
// UTF-8, or oversized values.
func validateTenantID(userID string) error {
	if userID == "" || strings.TrimSpace(userID) != userID || !utf8.ValidString(userID) {
		return ErrInvalidTenantID
	}
	if utf8.RuneCountInString(userID) > maxTenantIDRunes {
		return ErrInvalidTenantID
	}
	for _, r := range userID {
		if r < 0x20 || r == 0x7f {
			return ErrInvalidTenantID
		}
	}
	return nil
}

// tenantRLSError marks deterministic PostgreSQL tenant/RLS errors that
// queryTenantRows has already classified and logged under
// postgres_tenant_rls_error. Callers such as /api/ready can recognize these via
// the behavioral interface IsTenantRLSError() bool to skip futile retries and
// avoid duplicate connectivity alerts without importing adapters/postgres.
type tenantRLSError struct {
	err error
}

func (e *tenantRLSError) Error() string          { return e.err.Error() }
func (e *tenantRLSError) Unwrap() error          { return e.err }
func (e *tenantRLSError) IsTenantRLSError() bool { return true }

// redactTenantID scrubs any accidental occurrence of userID from an error
// message before logging (defense-in-depth if PostgreSQL ever echoes a bound
// parameter in a diagnostic message).
func redactTenantID(msg, userID string) string {
	if userID == "" {
		return msg
	}
	return strings.ReplaceAll(msg, userID, "[redacted]")
}

// queryTenantRows is the single auditable seam through which every
// ActivityRepository read executes SQL. It validates userID fail-closed,
// delegates to backend.queryTenant (1-RTT pipelined READ ONLY batch in
// production, savepoint in test transactions), verifies rows.Err(), and emits
// structured logs for invalid tenant IDs or PostgreSQL 42501 RLS errors
// without logging user IDs or SQL parameters.
func (r *ActivityRepository) queryTenantRows(
	ctx context.Context,
	userID string,
	op string,
	sql string,
	args []any,
	scan func(rows rowScanner) error,
) error {
	logger := r.log()
	if err := validateTenantID(userID); err != nil {
		logger.ErrorContext(ctx, "rejected invalid tenant context before database query",
			"event", tenantRLSErrorLogEvent,
			"reason", tenantRLSReasonInvalidCtx,
			"operation", op,
			"tenant_id_len", len(userID),
		)
		return &tenantRLSError{err: err}
	}

	err := r.backend.queryTenant(ctx, logger, userID, sql, args, func(rows pgx.Rows) error {
		return scan(rows)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		switch {
		case errors.As(err, &pgErr) && pgErr.Code == pgErrInsufficientPrivilege:
			logger.ErrorContext(ctx, "postgres permission or RLS enforcement error",
				"event", tenantRLSErrorLogEvent,
				"reason", tenantRLSReasonPostgres42501,
				"operation", op,
				"pg_code", pgErr.Code,
				"pg_message", redactTenantID(pgErr.Message, userID),
				"table_name", pgErr.TableName,
			)
			return &tenantRLSError{err: err}
		case errors.Is(err, errSetTenantContext) && !isCanceledErr(ctx, err):
			logger.ErrorContext(ctx, "failed to set transaction-local tenant context",
				"event", tenantRLSErrorLogEvent,
				"reason", tenantRLSReasonSetCtxFailed,
				"operation", op,
				"error", redactTenantID(err.Error(), userID),
			)
			return &tenantRLSError{err: err}
		}
		return err
	}
	return nil
}

// isCanceledErr reports whether an error came from request cancellation,
// deadline expiry, or PostgreSQL query_canceled (SQLSTATE 57014). Excluding
// these prevents normal client disconnects during set_config from firing the
// critical RLS alert.
func isCanceledErr(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgErrQueryCanceled
}

func (r *ActivityRepository) log() *slog.Logger {
	if r.logger != nil {
		return r.logger
	}
	return slog.Default()
}
