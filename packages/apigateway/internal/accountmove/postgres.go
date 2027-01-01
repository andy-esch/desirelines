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
	err := c.inPostgres(ctx, &pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		return readPostgres(ctx, tx, report)
	})
	if err != nil {
		return fmt.Errorf("check PostgreSQL: %w", err)
	}
	return nil
}

// inPostgres runs f in one transaction on its own connection.
func (c *Checker) inPostgres(ctx context.Context, options *pgx.TxOptions, f func(pgx.Tx) error) error {
	conn, err := pgx.Connect(ctx, c.PostgresURL)
	if err != nil {
		return fmt.Errorf("open PostgreSQL: %w", err)
	}
	defer func() {
		if closeErr := conn.Close(ctx); closeErr != nil {
			slog.Warn("close move check database", "error", closeErr)
		}
	}()
	return pgx.BeginTxFunc(ctx, conn, *options, f) //nolint:wrapcheck // Callers add the context.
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

	return checkEnforcement(ctx, tx, report)
}

// checkEnforcement matters because, without it, a write that started before the move
// could still land under the old UID after it.
func checkEnforcement(ctx context.Context, tx pgx.Tx, report *Report) error {
	var enforced bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM desirelines.activity_connection_write_policy WHERE singleton AND enforce_generation)`).Scan(&enforced); err != nil {
		return fmt.Errorf("read write policy: %w", err)
	}
	if !enforced {
		report.problem("PostgreSQL isn't enforcing connection generations")
	}
	return nil
}

// moveRows gives the new UID every row that the old one owns. It commits only if the
// result matches the record exactly, so running it again after a commit changes nothing.
// The caller must use read committed isolation, which the connection lock requires.
func moveRows(ctx context.Context, tx pgx.Tx, record *Record) error {
	// Writers hold this lock too. Give up rather than wait behind one that is stuck.
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return fmt.Errorf("set lock timeout: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT desirelines.lock_activity_connection($1, $2, TRUE)`, activityconnection.Provider, record.OldUID); err != nil {
		return fmt.Errorf("lock the connection: %w", err)
	}
	for _, table := range []string{"activities", "activity_deletion_fences", "activity_connection_generations"} {
		if _, err := tx.Exec(ctx, `UPDATE `+pgx.Identifier{"desirelines", table}.Sanitize()+` SET user_id=$2 WHERE user_id=$1`, record.OldUID, record.NewUID); err != nil {
			return fmt.Errorf("move %s: %w", table, err)
		}
	}

	var rows Rows
	var connections, matching int64
	if err := tx.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM desirelines.activities WHERE user_id=$1),
 (SELECT count(*) FROM desirelines.activity_deletion_fences WHERE user_id=$1),
 (SELECT count(*) FROM desirelines.activity_connection_generations WHERE user_id=$1),
 (SELECT count(*) FROM desirelines.activity_connection_generations WHERE user_id=$1 AND source=$2 AND external_owner_id=$3 AND generation=$4)`,
		record.NewUID, activityconnection.Provider, record.OldUID, record.Generation).Scan(&rows.Activities, &rows.DeletionFences, &connections, &matching); err != nil {
		return fmt.Errorf("count moved rows: %w", err)
	}
	report := Report{}
	if want := (Rows{Activities: record.Activities, DeletionFences: record.DeletionFences}); rows != want {
		report.problem("PostgreSQL has %d activities and %d deletion fences to move, but the move recorded %d and %d",
			rows.Activities, rows.DeletionFences, want.Activities, want.DeletionFences)
	}
	if connections != 1 || matching != 1 {
		report.problem("PostgreSQL's connection row isn't the one that this move recorded")
	}
	if err := checkEnforcement(ctx, tx, &report); err != nil {
		return err
	}
	if len(report.Problems) > 0 {
		return blocked(report.Problems...)
	}
	return nil
}
