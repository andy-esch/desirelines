package accountmove

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/jackc/pgx/v5"
)

// Rows counts what the move must carry over in PostgreSQL.
type Rows struct {
	Activities     int64 `json:"activities"`
	DeletionFences int64 `json:"deletion_fences"`
}

func (c *Checker) checkPostgres(ctx context.Context, report *Report) error {
	conn, err := pgx.Connect(ctx, c.PostgresURL)
	if err != nil {
		return fmt.Errorf("open PostgreSQL: %w", err)
	}
	defer func() {
		if closeErr := conn.Close(ctx); closeErr != nil {
			slog.Warn("close move check database", "error", closeErr)
		}
	}()
	err = pgx.BeginTxFunc(ctx, conn, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		return readPostgres(ctx, tx, report)
	})
	if err != nil {
		return fmt.Errorf("check PostgreSQL: %w", err)
	}
	return nil
}

func readPostgres(ctx context.Context, tx pgx.Tx, report *Report) error {
	// Only the table owner may change connection rows. The inventory has already
	// checked that row-level security hides nothing from this login.
	var owner, newHasRows bool
	if err := tx.QueryRow(ctx, `SELECT bool_and(pg_has_role(relowner, 'USAGE'))
 AND has_function_privilege('desirelines.lock_activity_connection(text,text,boolean)', 'EXECUTE') FROM pg_class WHERE oid IN (
 'desirelines.activities'::regclass, 'desirelines.activity_deletion_fences'::regclass, 'desirelines.activity_connection_generations'::regclass)`).Scan(&owner); err != nil {
		return fmt.Errorf("read table owner: %w", err)
	}
	if !owner {
		report.problem("the PostgreSQL login can't move rows; use the admin login")
		return nil // It may not be able to read them either.
	}
	if err := tx.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM desirelines.activities WHERE user_id=$1),
 (SELECT count(*) FROM desirelines.activity_deletion_fences WHERE user_id=$1),
 EXISTS (SELECT 1 FROM desirelines.activities WHERE user_id=$2)
  OR EXISTS (SELECT 1 FROM desirelines.activity_deletion_fences WHERE user_id=$2)
  OR EXISTS (SELECT 1 FROM desirelines.activity_connection_generations WHERE user_id=$2)`,
		report.OldUID, report.NewUID).Scan(&report.Rows.Activities, &report.Rows.DeletionFences, &newHasRows); err != nil {
		return fmt.Errorf("count rows: %w", err)
	}
	if newHasRows {
		report.problem("PostgreSQL already has rows for the new UID")
	}

	var uid, generation string
	err := tx.QueryRow(ctx, `SELECT user_id, generation FROM desirelines.activity_connection_generations WHERE source=$1 AND external_owner_id=$2`,
		activityconnection.Provider, report.OldUID).Scan(&uid, &generation)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read connection row: %w", err)
	}
	if err != nil || uid != report.OldUID || generation != report.Generation {
		report.problem("PostgreSQL's connection row is missing or differs from the registry")
	}

	// Without enforcement, a write that started before the move could still land
	// under the old UID after it.
	var enforced bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM desirelines.activity_connection_write_policy WHERE singleton AND enforce_generation)`).Scan(&enforced); err != nil {
		return fmt.Errorf("read write policy: %w", err)
	}
	if !enforced {
		report.problem("PostgreSQL isn't enforcing connection generations")
	}
	return nil
}
