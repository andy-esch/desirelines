package accountmove

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/connectionbootstrap"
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

const notOwner = "the PostgreSQL login can't move rows; use the admin login"

// ownsTables matters because only the table owner may change connection rows.
func ownsTables(ctx context.Context, tx pgx.Tx) (bool, error) {
	var owner bool
	if err := tx.QueryRow(ctx, `SELECT bool_and(pg_has_role(relowner, 'USAGE'))
 AND has_function_privilege('desirelines.lock_activity_connection(text,text,boolean)', 'EXECUTE') FROM pg_class WHERE oid IN (
 'desirelines.activities'::regclass, 'desirelines.activity_deletion_fences'::regclass, 'desirelines.activity_connection_generations'::regclass)`).Scan(&owner); err != nil {
		return false, fmt.Errorf("read table owner: %w", err)
	}
	return owner, nil
}

// readPostgres relies on the inventory to check that row-level security hides nothing.
func readPostgres(ctx context.Context, tx pgx.Tx, report *Report) error {
	var newHasRows bool
	if allowed, err := ownsTables(ctx, tx); err != nil {
		return err
	} else if !allowed {
		report.problem(notOwner)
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

// checkMovedRows looks again at a finished step, because later steps build on it.
func (m *Mover) checkMovedRows(ctx context.Context, record *Record) error {
	err := m.inPostgres(ctx, &pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error { return requireMovedRows(ctx, tx, record) })
	if err != nil {
		return fmt.Errorf("check moved rows: %w", err)
	}
	return nil
}

func requireMovedRows(ctx context.Context, tx pgx.Tx, record *Record) error {
	if err := checkAccess(ctx, tx); err != nil {
		return err
	}
	moved, err := rowsMoved(ctx, tx, record)
	if err == nil && !moved {
		return blocked("PostgreSQL still names the old UID")
	}
	return err
}

// moveRows gives the new UID every row that the old one owns, or changes nothing. The
// caller must use read committed isolation, which the connection lock requires.
func moveRows(ctx context.Context, tx pgx.Tx, record *Record) error {
	if err := checkAccess(ctx, tx); err != nil {
		return err
	}
	// Writers hold this lock too. Give up rather than wait behind one that is stuck.
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return fmt.Errorf("set lock timeout: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT desirelines.lock_activity_connection($1, $2, TRUE)`, activityconnection.Provider, record.OldUID); err != nil {
		return fmt.Errorf("lock the connection: %w", err)
	}
	if moved, err := rowsMoved(ctx, tx, record); moved || err != nil {
		return err
	}
	for _, table := range []struct {
		name string
		rows int64
	}{{"activities", record.Activities}, {"activity_deletion_fences", record.DeletionFences}, {"activity_connection_generations", 1}} {
		tag, err := tx.Exec(ctx, `UPDATE `+pgx.Identifier{"desirelines", table.name}.Sanitize()+` SET user_id=$2 WHERE user_id=$1`, record.OldUID, record.NewUID)
		if err != nil {
			return fmt.Errorf("move %s: %w", table.name, err)
		}
		if tag.RowsAffected() != table.rows {
			return blocked(fmt.Sprintf("%s changed during the move", table.name))
		}
	}
	return nil
}

// checkAccess stops a login that would miss rows or couldn't move them.
func checkAccess(ctx context.Context, tx pgx.Tx) error {
	owner, err := ownsTables(ctx, tx)
	if err != nil {
		return err
	}
	if !owner {
		return blocked(notOwner)
	}
	if err = connectionbootstrap.CheckOwnerVisibility(ctx, tx); err != nil {
		return fmt.Errorf("check visible rows: %w", err)
	}
	return nil
}

// rowsMoved reports whether the rows have already moved. It fails if they are in any
// state that the move doesn't expect.
func rowsMoved(ctx context.Context, tx pgx.Tx, record *Record) (bool, error) {
	var found ownedRows
	if err := tx.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM desirelines.activities WHERE user_id=$1),
 (SELECT count(*) FROM desirelines.activity_deletion_fences WHERE user_id=$1),
 (SELECT count(*) FROM desirelines.activities WHERE user_id=$2),
 (SELECT count(*) FROM desirelines.activity_deletion_fences WHERE user_id=$2),
 (SELECT count(*) FROM desirelines.activity_connection_generations WHERE user_id IN ($1, $2)),
 COALESCE((SELECT user_id FROM desirelines.activity_connection_generations WHERE source=$3 AND external_owner_id=$1 AND generation=$4), '')`,
		record.OldUID, record.NewUID, activityconnection.Provider, record.Generation).Scan(
		&found.before.Activities, &found.before.DeletionFences, &found.after.Activities, &found.after.DeletionFences, &found.connections, &found.connectedUID); err != nil {
		return false, fmt.Errorf("count rows: %w", err)
	}
	report := Report{}
	moved := found.check(record, &report)
	if err := checkEnforcement(ctx, tx, &report); err != nil {
		return false, err
	}
	if len(report.Problems) > 0 {
		return false, blocked(report.Problems...)
	}
	return moved, nil
}

// ownedRows is what the two UIDs own.
type ownedRows struct {
	before, after Rows   // Under the old and the new UID.
	connections   int64  // Under either.
	connectedUID  string // Who owns the recorded connection, or empty.
}

// check reports whether the rows have moved. The connection row decides, because it moves
// in the same transaction as the rest. Before that, every count must match. Afterwards the
// account may gain rows, but never lose any: deleting an activity leaves a fence.
func (r *ownedRows) check(record *Record, report *Report) bool {
	moved := r.connectedUID == record.NewUID
	switch {
	case r.connections != 1 || (!moved && r.connectedUID != record.OldUID):
		report.problem("PostgreSQL's connection row isn't the one that this move recorded")
	case moved && r.before != Rows{}:
		report.problem("PostgreSQL has rows under the old UID again")
	case moved && r.after.Activities+r.after.DeletionFences < record.Activities+record.DeletionFences:
		report.problem("PostgreSQL has only %d activities and %d deletion fences for the new UID, but the move recorded %d and %d",
			r.after.Activities, r.after.DeletionFences, record.Activities, record.DeletionFences)
	case !moved && r.after != Rows{}:
		report.problem("PostgreSQL already has rows for the new UID")
	case !moved && r.before != Rows{Activities: record.Activities, DeletionFences: record.DeletionFences}:
		report.problem("PostgreSQL has %d activities and %d deletion fences to move, but the move recorded %d and %d",
			r.before.Activities, r.before.DeletionFences, record.Activities, record.DeletionFences)
	}
	return moved
}
