//go:build integration

package accountmove

import (
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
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
