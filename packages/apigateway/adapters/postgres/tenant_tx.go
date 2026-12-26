package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// setTenantConfigSQL binds the authenticated server-side tenant ID into the
	// current transaction only (is_local = true). Transaction-local scope is
	// mandatory under Neon's PgBouncer transaction pooling so no tenant state
	// can survive commit, rollback, or connection reuse across requests.
	setTenantConfigSQL = "SELECT set_config('app.current_user_id', $1, true)"

	// maxTenantIDRunes matches the database schema bound on user_id
	// (char_length(user_id) BETWEEN 1 AND 128) and Firebase Auth's 128-char UID limit.
	maxTenantIDRunes = 128

	// rollbackTimeout bounds deferred transaction cleanup after a canceled or
	// timed-out request so pooled connections return clean without hanging.
	rollbackTimeout = 5 * time.Second

	// pgErrInsufficientPrivilege is PostgreSQL SQLSTATE 42501, raised on
	// permission denials including RLS policy violations or SET row_security = off.
	pgErrInsufficientPrivilege = "42501"
)

// ErrInvalidTenantID is returned when a repository call receives an empty,
// malformed, or oversized tenant identifier. It fails closed before opening a
// database transaction.
var ErrInvalidTenantID = errors.New("invalid tenant ID")

// txBackend is the minimal transaction-capable database boundary required by
// ActivityRepository. Keeping query execution behind beginReadTx ensures every
// tenant-scoped read runs inside an explicit transaction with app.current_user_id
// set locally; no raw pool query path exists on the repository.
type txBackend interface {
	beginReadTx(ctx context.Context) (tx pgx.Tx, isSavepoint bool, err error)
	ping(ctx context.Context) error
}

// poolBackend executes production reads as top-level READ ONLY transactions on
// the pgxpool.Pool.
type poolBackend struct {
	pool *Pool
}

func (b *poolBackend) beginReadTx(ctx context.Context) (pgx.Tx, bool, error) {
	if b.pool == nil || b.pool.Pool == nil {
		return nil, false, errors.New("postgres pool is nil")
	}
	tx, err := b.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, false, fmt.Errorf("pool begin read tx: %w", err)
	}
	return tx, false, nil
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

// pgxTxBackend executes reads inside nested SAVEPOINTs of a caller-owned
// transaction (used by integration tests for outer rollback isolation).
type pgxTxBackend struct {
	tx pgx.Tx
}

func (b *pgxTxBackend) beginReadTx(ctx context.Context) (pgx.Tx, bool, error) {
	if b.tx == nil {
		return nil, false, errors.New("postgres transaction is nil")
	}
	subTx, err := b.tx.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("begin savepoint: %w", err)
	}
	return subTx, true, nil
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

// withTenantTx runs fn inside an explicit transaction whose transaction-local
// app.current_user_id GUC is bound to the authenticated userID.
//
// Lifecycle guarantees:
//   - Rejects invalid tenant IDs before acquiring a connection.
//   - On error, context cancellation, or panic inside fn, rolls back using a
//     bounded non-canceled context so the pooled connection returns clean.
//   - For top-level pool transactions, commits on success (clearing SET LOCAL
//     at transaction end).
//   - For nested test savepoints, rolls back the read-only savepoint on return
//     so SET LOCAL does not leak into the caller's outer test transaction.
func (r *ActivityRepository) withTenantTx(
	ctx context.Context,
	userID string,
	fn func(ctx context.Context, q DBQuerier) error,
) error {
	if err := validateTenantID(userID); err != nil {
		slog.ErrorContext(ctx, "rejected invalid tenant context before database query",
			"tenant_id_len", len(userID),
		)
		return err
	}

	tx, isSavepoint, err := r.backend.beginReadTx(ctx)
	if err != nil {
		return fmt.Errorf("begin tenant transaction: %w", err)
	}

	committed := false
	defer func() {
		if committed {
			return
		}
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		if rbErr := tx.Rollback(rbCtx); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			slog.WarnContext(ctx, "failed to rollback tenant transaction", "error", rbErr)
		}
	}()

	if _, err = tx.Exec(ctx, setTenantConfigSQL, userID); err != nil {
		slog.ErrorContext(ctx, "failed to set transaction-local tenant context", "error", err)
		return fmt.Errorf("set tenant context: %w", err)
	}

	if err = fn(ctx, tx); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgErrInsufficientPrivilege {
			slog.ErrorContext(ctx, "postgres permission or RLS enforcement error",
				"pg_code", pgErr.Code,
			)
		}
		return err
	}

	// Read-only nested savepoints (integration test harness) roll back via the
	// defer so SET LOCAL app.current_user_id reverts cleanly to the parent tx.
	if isSavepoint {
		return nil
	}

	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit tenant transaction: %w", err)
	}
	committed = true
	return nil
}
