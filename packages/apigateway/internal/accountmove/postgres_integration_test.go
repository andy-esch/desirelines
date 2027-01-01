//go:build integration

package accountmove

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestReadPostgresOnTheRealSchema needs a database with every migration applied.
// It rolls back everything it writes.
func TestReadPostgresOnTheRealSchema(t *testing.T) {
	url := os.Getenv("POSTGRES_CONNECTION_STRING")
	if url == "" {
		t.Skip("POSTGRES_CONNECTION_STRING not set")
	}
	conn, err := pgx.Connect(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(t.Context()) })

	const generation = "2026-01-02T03:04:05.000006Z"
	for name, tc := range map[string]struct {
		setup string
		want  []string
	}{
		"owner": {"SELECT 1", nil},
		// Like the service logins, it can read activities but doesn't own them.
		"another login": {`CREATE ROLE move_check_service; GRANT USAGE ON SCHEMA desirelines TO move_check_service;
 GRANT SELECT ON desirelines.activities TO move_check_service; SET LOCAL ROLE move_check_service`,
			[]string{"the PostgreSQL login can't move rows; use the admin login"}},
		"not enforced": {"UPDATE desirelines.activity_connection_write_policy SET enforce_generation = FALSE",
			[]string{"PostgreSQL isn't enforcing connection generations"}},
		"new account bound": {"UPDATE desirelines.activity_connection_generations SET user_id = 'newUID'",
			[]string{"PostgreSQL already has rows for the new UID", "PostgreSQL's connection row is missing or differs from the registry"}},
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := conn.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(t.Context()) }()
			for _, statement := range []string{
				"UPDATE desirelines.activity_connection_write_policy SET enforce_generation = TRUE",
				"DELETE FROM desirelines.activity_connection_generations",
				"INSERT INTO desirelines.activity_connection_generations(source, external_owner_id, user_id, generation) VALUES ('strava', '123', '123', '" + generation + "')",
				tc.setup,
			} {
				if _, err = tx.Exec(t.Context(), statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
			report := Report{Pair: Pair{OldUID: "123", NewUID: "newUID"}, Generation: generation}
			if err = readPostgres(t.Context(), tx, &report); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(report.Problems, tc.want) {
				t.Fatalf("problems = %q, want %q", report.Problems, tc.want)
			}
		})
	}
}

// TestMoveRowsOnTheRealSchema rolls back everything it writes.
func TestMoveRowsOnTheRealSchema(t *testing.T) {
	url := os.Getenv("POSTGRES_CONNECTION_STRING")
	if url == "" {
		t.Skip("POSTGRES_CONNECTION_STRING not set")
	}
	connect := func() *pgx.Conn {
		conn, err := pgx.Connect(t.Context(), url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close(context.Background()) })
		return conn
	}
	const athlete, generation = "900000123", "2026-01-02T03:04:05.000006Z"
	tx, err := connect().Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	exec := func(statement string, args ...any) error {
		_, execErr := tx.Exec(t.Context(), statement, args...)
		return execErr
	}
	for _, statement := range []string{
		"UPDATE desirelines.activity_connection_write_policy SET enforce_generation = TRUE",
		"INSERT INTO desirelines.activity_connection_generations(source, external_owner_id, user_id, generation) VALUES ('strava', '" + athlete + "', '" + athlete + "', '" + generation + "')",
		"INSERT INTO desirelines.activity_deletion_fences(source, external_id, user_id, external_owner_id, deletion_event_time) VALUES ('strava', '900000009', '" + athlete + "', '" + athlete + "', 1767312000)",
		`INSERT INTO desirelines.activities(id, user_id, source, type, sport, start_date_local, year, distance, moving_time, elapsed_time)
 OVERRIDING SYSTEM VALUE VALUES (900000001, '` + athlete + `', 'strava', 'Run', 'running', '2026-01-02', 2026, 1, 1, 1), (900000002, 'bystander', 'strava', 'Run', 'running', '2026-01-02', 2026, 1, 1, 1)`,
		"INSERT INTO desirelines.activity_external_ids(source, external_id, activity_id, external_owner_id) VALUES ('strava', '900000001', 900000001, '" + athlete + "')",
		// Like the admin login, this one is bound by row-level security but owns the tables.
		"CREATE ROLE move_rows_admin IN ROLE desirelines_ddl_grp; CREATE ROLE move_rows_service",
		"SET LOCAL ROLE move_rows_admin",
	} {
		if err = exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}

	// A writer that is still saving an activity holds the same lock.
	writer, err := connect().Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = writer.Exec(t.Context(), "SELECT desirelines.lock_activity_connection('strava', $1, FALSE)", athlete); err != nil {
		t.Fatal(err)
	}
	if err = exec("SAVEPOINT before"); err != nil {
		t.Fatal(err)
	}
	record := Record{OldUID: athlete, NewUID: "newUID", Generation: generation, Activities: 1, DeletionFences: 1}
	var timeout *pgconn.PgError
	if err = moveRows(t.Context(), tx, &record); !errors.As(err, &timeout) || timeout.Code != "55P03" {
		t.Fatalf("moved rows during a write: %v", err)
	}
	if err = errors.Join(writer.Rollback(t.Context()), exec("ROLLBACK TO before")); err != nil {
		t.Fatal(err)
	}
	wrongLogins := map[string]string{
		"ALTER TABLE desirelines.activity_deletion_fences FORCE ROW LEVEL SECURITY":                            "RLS-filtered",
		"RESET ROLE; GRANT USAGE ON SCHEMA desirelines TO move_rows_service; SET LOCAL ROLE move_rows_service": "use the admin login",
	}
	for statement, problem := range wrongLogins {
		if err = exec(statement); err != nil {
			t.Fatal(err)
		}
		if err = moveRows(t.Context(), tx, &record); err == nil || !strings.Contains(err.Error(), problem) {
			t.Fatalf("error = %v, want %s", err, problem)
		}
		if err = exec("ROLLBACK TO before"); err != nil {
			t.Fatal(err)
		}
	}

	for range 2 { // The second run finds nothing to do.
		if err = moveRows(t.Context(), tx, &record); err != nil {
			t.Fatal(err)
		}
	}
	if err = errors.Join(requireMovedRows(t.Context(), tx, &record), exec("SAVEPOINT moved")); err != nil {
		t.Fatal(err)
	}
	for statement, problem := range wrongLogins {
		if err = exec(statement); err != nil {
			t.Fatal(err)
		}
		if err = requireMovedRows(t.Context(), tx, &record); err == nil || !strings.Contains(err.Error(), problem) {
			t.Fatalf("error = %v, want %s", err, problem)
		}
		if err = exec("ROLLBACK TO moved"); err != nil {
			t.Fatal(err)
		}
	}
	var moved, bystander, linked string
	if err = tx.QueryRow(t.Context(), `SELECT (SELECT user_id FROM desirelines.activities WHERE id=900000001),
 (SELECT user_id FROM desirelines.activities WHERE id=900000002),
 (SELECT external_owner_id FROM desirelines.activity_external_ids WHERE activity_id=900000001)`).Scan(&moved, &bystander, &linked); err != nil {
		t.Fatal(err)
	}
	if moved != "newUID" || bystander != "bystander" || linked != athlete {
		t.Fatalf("owners = %s, %s, %s", moved, bystander, linked)
	}
	// The writer's own guard accepts the new UID and refuses the old one.
	const guard = "SELECT desirelines.guard_activity_connection_write('strava', $1, $2, $3)"
	if err = exec(guard, athlete, "newUID", generation); err != nil {
		t.Fatal(err)
	}
	if err = exec(guard, athlete, athlete, generation); err == nil {
		t.Fatal("a write under the old UID was accepted")
	}
}
