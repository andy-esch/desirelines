//go:build integration

package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/adapters/postgres"
	"github.com/andy-esch/desirelines/packages/apigateway/repository"
	"github.com/andy-esch/desirelines/packages/shared/otel"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var rlsProtectedTables = []string{
	"activities",
	"activity_routes",
	"activity_regions",
	"activity_external_ids",
	"activity_deletion_fences",
	"deleted_activities",
	"activity_connection_generations",
}

func randomHex(t *testing.T, nBytes int) string {
	t.Helper()
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("randomHex: %v", err)
	}
	return hex.EncodeToString(b)
}

func repoRootFromTest(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve caller path")
	}
	// packages/apigateway/adapters/postgres/rls_integration_test.go -> repo root
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", ".."))
}

// rlsTestEnv owns an isolated ephemeral Postgres database migrated through all
// schemas/database/migrations/V*.sql, plus a dedicated throwaway non-superuser,
// non-owner, NOBYPASSRLS login role in desirelines_ro_grp.
type rlsTestEnv struct {
	adminPool  *pgxpool.Pool
	apiPool    *pgxpool.Pool
	apiConnStr string
	apiRole    string
	dbName     string
}

func applyMigrationsToPool(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	root := repoRootFromTest(t)

	beforePath := filepath.Join(root, "schemas", "database", "callbacks", "beforeMigrate.sql")
	// #nosec G304 -- reading static repository migration fixture inside integration test.
	beforeMigrate, err := os.ReadFile(beforePath)
	if err != nil {
		t.Fatalf("read beforeMigrate.sql: %v", err)
	}
	if _, err = pool.Exec(ctx, string(beforeMigrate)); err != nil {
		t.Fatalf("apply beforeMigrate.sql: %v", err)
	}

	migDir := filepath.Join(root, "schemas", "database", "migrations")
	entries, err := os.ReadDir(migDir)
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}
	var migFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "V") && strings.HasSuffix(e.Name(), ".sql") {
			migFiles = append(migFiles, e.Name())
		}
	}
	sort.Strings(migFiles)
	for _, name := range migFiles {
		// #nosec G304 -- reading versioned migration file from repository migrations dir.
		sqlBytes, readErr := os.ReadFile(filepath.Join(migDir, name))
		if readErr != nil {
			t.Fatalf("read migration %s: %v", name, readErr)
		}
		if _, execErr := pool.Exec(ctx, string(sqlBytes)); execErr != nil {
			t.Fatalf("apply migration %s: %v", name, execErr)
		}
	}
}

func setupRLSTestEnv(t *testing.T, maxAPIConns int32) *rlsTestEnv {
	t.Helper()
	baseConnStr := os.Getenv("POSTGRES_CONNECTION_STRING")
	if baseConnStr == "" {
		t.Skip("POSTGRES_CONNECTION_STRING not set, skipping RLS integration tests")
	}

	ctx := t.Context()
	suffix := randomHex(t, 6)
	dbName := "desirelines_rls_" + suffix
	apiRole := "rls_api_" + suffix
	apiPass := "pw_" + randomHex(t, 12)

	adminBase, err := pgx.Connect(ctx, baseConnStr)
	if err != nil {
		t.Fatalf("connect admin base: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = adminBase.Exec(cleanCtx, fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, dbName)) //nolint:errcheck // best-effort test cleanup
		_, _ = adminBase.Exec(cleanCtx, fmt.Sprintf(`DROP ROLE IF EXISTS %q`, apiRole))                 //nolint:errcheck // best-effort test cleanup
		_ = adminBase.Close(cleanCtx)                                                                   //nolint:errcheck // best-effort test cleanup
	})

	if _, err = adminBase.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %q`, dbName)); err != nil {
		t.Fatalf("create isolated RLS database: %v", err)
	}

	adminURL, err := url.Parse(baseConnStr)
	if err != nil {
		t.Fatalf("parse base conn string: %v", err)
	}
	adminURL.Path = "/" + dbName
	adminPool, err := pgxpool.New(ctx, adminURL.String())
	if err != nil {
		t.Fatalf("open admin pool on %s: %v", dbName, err)
	}
	t.Cleanup(adminPool.Close)

	applyMigrationsToPool(t, adminPool)

	// Throwaway least-privilege login identical in attributes to production `apigateway`.
	createRoleSQL := fmt.Sprintf(`
		CREATE ROLE %q LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS INHERIT PASSWORD '%s';
		GRANT desirelines_ro_grp TO %q;
		ALTER ROLE %q SET search_path = desirelines, extensions, public;
		GRANT CONNECT ON DATABASE %q TO %q;
	`, apiRole, apiPass, apiRole, apiRole, dbName, apiRole)
	if _, err = adminPool.Exec(ctx, createRoleSQL); err != nil {
		t.Fatalf("create throwaway API role: %v", err)
	}

	apiURL := *adminURL
	apiURL.User = url.UserPassword(apiRole, apiPass)
	q := apiURL.Query()
	q.Set("application_name", "rls-adversarial-test")
	apiURL.RawQuery = q.Encode()

	apiCfg, err := pgxpool.ParseConfig(apiURL.String())
	if err != nil {
		t.Fatalf("parse api pool config: %v", err)
	}
	apiCfg.MaxConns = maxAPIConns
	apiCfg.MinConns = maxAPIConns
	apiPool, err := pgxpool.NewWithConfig(ctx, apiCfg)
	if err != nil {
		t.Fatalf("open api pool: %v", err)
	}
	t.Cleanup(apiPool.Close)

	return &rlsTestEnv{
		adminPool:  adminPool,
		apiPool:    apiPool,
		apiConnStr: apiURL.String(),
		apiRole:    apiRole,
		dbName:     dbName,
	}
}

func (e *rlsTestEnv) enableRLS(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	for _, tbl := range rlsProtectedTables {
		sql := fmt.Sprintf(`SET ROLE desirelines_ddl_grp; ALTER TABLE desirelines.%s ENABLE ROW LEVEL SECURITY; RESET ROLE;`, tbl)
		if _, err := e.adminPool.Exec(ctx, sql); err != nil {
			t.Fatalf("enable RLS on %s: %v", tbl, err)
		}
	}
}

func (e *rlsTestEnv) seedTwoTenants(t *testing.T) tenantFixtures {
	t.Helper()
	ctx := t.Context()
	tx, err := e.adminPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed below

	f := seedTenantIsolationFixtures(t, tx)

	if _, err = tx.Exec(ctx, `
		INSERT INTO desirelines.activity_deletion_fences
			(source, external_id, user_id, external_owner_id, deletion_event_time)
		VALUES
			('strava', '999001', $1, 'strava-owner-a', 100),
			('strava', '999002', $2, 'strava-owner-b', 100)
	`, tenantUserA, tenantUserB); err != nil {
		t.Fatalf("seed deletion fences: %v", err)
	}
	if _, err = tx.Exec(ctx, `
		INSERT INTO desirelines.deleted_activities (source, external_id, deletion_event_time)
		VALUES ('strava', '999003', 100)
	`); err != nil {
		t.Fatalf("seed deleted_activities: %v", err)
	}
	if _, err = tx.Exec(ctx, `
		INSERT INTO desirelines.activity_connection_generations
			(source, external_owner_id, user_id, generation)
		VALUES ('strava', 'strava-owner-a', $1, '2026-12-11T00:00:00Z')
	`, tenantUserA); err != nil {
		t.Fatalf("seed connection generations: %v", err)
	}

	if err = tx.Commit(ctx); err != nil {
		t.Fatalf("commit seed tx: %v", err)
	}
	return f
}

func queryIDsInTenantTx(t *testing.T, pool *pgxpool.Pool, tenantID string, setContext bool, sql string, args ...any) []int64 {
	t.Helper()
	ctx := t.Context()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only test tx

	if setContext {
		if _, err = tx.Exec(ctx, "SELECT set_config('app.current_user_id', $1, true)", tenantID); err != nil {
			t.Fatalf("set_config: %v", err)
		}
	}

	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if scanErr := rows.Scan(&id); scanErr != nil {
			t.Fatalf("scan id: %v", scanErr)
		}
		ids = append(ids, id)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		t.Fatalf("rows err: %v", rowsErr)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatalf("commit tx: %v", err)
	}
	return ids
}

// TestIntegration_RLS_AdversarialIsolation proves PostgreSQL Row-Level Security
// enforces tenant isolation independently of application WHERE user_id clauses,
// fails closed on missing/malformed context, blocks privilege escalation, stays
// clean across 1-connection pool reuse, and preserves indexed query plans.
func TestIntegration_RLS_AdversarialIsolation(t *testing.T) {
	env := setupRLSTestEnv(t, 1)
	f := env.seedTwoTenants(t)

	allIDs := []int64{f.aSharedRun, f.aOnlyRide, f.aIndoorYoga, f.bSharedRun, f.bOnlySwim, f.bSecondRun}
	userAIDs := []int64{f.aSharedRun, f.aOnlyRide, f.aIndoorYoga}
	userBIDs := []int64{f.bSharedRun, f.bOnlySwim, f.bSecondRun}

	t.Run("BeforeVsAfterEnable_OmittedPredicate", func(t *testing.T) {
		before := queryIDsInTenantTx(t, env.apiPool, tenantUserA, true,
			"SELECT id FROM desirelines.activities ORDER BY id")
		if !slices.Equal(before, allIDs) {
			t.Fatalf("before RLS enable: got %v, want all %v (stage 1 must keep RLS disabled until stage 2)", before, allIDs)
		}
		env.enableRLS(t)
		after := queryIDsInTenantTx(t, env.apiPool, tenantUserA, true,
			"SELECT id FROM desirelines.activities ORDER BY id")
		if !slices.Equal(after, userAIDs) {
			t.Fatalf("after RLS enable with omitted WHERE user_id: got %v, want only User A %v", after, userAIDs)
		}
	})

	t.Run("RawAdversarialQueries_AllTables", func(t *testing.T) {
		assertRawAdversarialQueries(t, env, &f, userAIDs, userBIDs)
	})

	t.Run("FailClosed_MissingEmptyMalformedContext", func(t *testing.T) {
		assertFailClosedContexts(t, env)
	})

	t.Run("PrivilegeEscalationAndWriteBlocking", func(t *testing.T) {
		assertPrivilegeEscalationBlocked(t, env)
	})

	t.Run("OneConnectionPool_ReuseAcrossBoundaries", func(t *testing.T) {
		assertOneConnectionPoolReuse(t, env, userAIDs, userBIDs)
	})

	t.Run("Repository_AllMethods_AsAPIGatewayRole", func(t *testing.T) {
		assertRepositoryUnderRLS(t, env, &f)
	})

	t.Run("ExplainAnalyze_IndexedPlansUnderRLS", func(t *testing.T) {
		assertIndexedPlansUnderRLS(t, env)
	})
}

func assertRawAdversarialQueries(t *testing.T, env *rlsTestEnv, f *tenantFixtures, userAIDs, userBIDs []int64) {
	t.Helper()
	assertActivityAndChildTableIsolation(t, env, f, userAIDs, userBIDs)
	assertDenyAndReferenceTables(t, env)
}

func assertActivityAndChildTableIsolation(t *testing.T, env *rlsTestEnv, f *tenantFixtures, userAIDs, userBIDs []int64) {
	t.Helper()
	if got := queryIDsInTenantTx(t, env.apiPool, tenantUserA, true,
		"SELECT id FROM desirelines.activities ORDER BY id"); !slices.Equal(got, userAIDs) {
		t.Errorf("User A activities = %v, want %v", got, userAIDs)
	}
	if got := queryIDsInTenantTx(t, env.apiPool, tenantUserB, true,
		"SELECT id FROM desirelines.activities ORDER BY id"); !slices.Equal(got, userBIDs) {
		t.Errorf("User B activities = %v, want %v", got, userBIDs)
	}
	if got := queryIDsInTenantTx(t, env.apiPool, tenantUserEmpty, true,
		"SELECT id FROM desirelines.activities ORDER BY id"); len(got) != 0 {
		t.Errorf("empty user activities = %v, want []", got)
	}
	if got := queryIDsInTenantTx(t, env.apiPool, tenantUserA, true,
		"SELECT id FROM desirelines.activities WHERE id = $1", f.bSharedRun); len(got) != 0 {
		t.Errorf("User A direct lookup of B activity = %v, want []", got)
	}
	if got := queryIDsInTenantTx(t, env.apiPool, tenantUserA, true,
		"SELECT activity_id FROM desirelines.activity_routes ORDER BY activity_id"); !slices.Equal(got, []int64{f.aSharedRun, f.aOnlyRide}) {
		t.Errorf("User A direct activity_routes = %v, want [%d %d]", got, f.aSharedRun, f.aOnlyRide)
	}
	if got := queryIDsInTenantTx(t, env.apiPool, tenantUserA, true,
		"SELECT activity_id FROM desirelines.activity_routes WHERE activity_id = $1", f.bSharedRun); len(got) != 0 {
		t.Errorf("User A direct lookup of B route = %v, want []", got)
	}
	if got := queryIDsInTenantTx(t, env.apiPool, tenantUserA, true,
		"SELECT DISTINCT activity_id FROM desirelines.activity_regions ORDER BY activity_id"); !slices.Equal(got, []int64{f.aSharedRun, f.aOnlyRide}) {
		t.Errorf("User A direct activity_regions = %v, want [%d %d]", got, f.aSharedRun, f.aOnlyRide)
	}
	if got := queryIDsInTenantTx(t, env.apiPool, tenantUserA, true,
		`SELECT count(*)::bigint
		 FROM desirelines.activity_regions ar
		 JOIN desirelines.regions r ON r.id = ar.region_id
		 WHERE r.id = $1`, f.sharedRegion); !slices.Equal(got, []int64{1}) {
		t.Errorf("User A shared-region tag count = %v, want [1]", got)
	}
	if got := queryIDsInTenantTx(t, env.apiPool, tenantUserA, true,
		"SELECT activity_id FROM desirelines.activity_external_ids ORDER BY activity_id"); !slices.Equal(got, userAIDs) {
		t.Errorf("User A direct activity_external_ids = %v, want %v", got, userAIDs)
	}
	// Aggregate without WHERE user_id: sums ONLY User A (1111 + 2222 + 0 = 3333).
	if got := queryIDsInTenantTx(t, env.apiPool, tenantUserA, true,
		"SELECT COALESCE(SUM(distance), 0)::bigint FROM desirelines.activities"); !slices.Equal(got, []int64{3333}) {
		t.Errorf("User A predicate-less SUM(distance) = %v, want [3333]", got)
	}
}

func assertDenyAndReferenceTables(t *testing.T, env *rlsTestEnv) {
	t.Helper()
	// Default-deny tables for ro_grp: 0 rows even with a valid tenant context.
	for _, denyTbl := range []string{"activity_deletion_fences", "deleted_activities"} {
		cnt := queryIDsInTenantTx(t, env.apiPool, tenantUserA, true,
			fmt.Sprintf("SELECT count(*)::bigint FROM desirelines.%s", denyTbl))
		if !slices.Equal(cnt, []int64{0}) {
			t.Errorf("User A count(%s) = %v, want [0] (default-deny)", denyTbl, cnt)
		}
	}

	// Private connection-binding table: permission denied.
	var dummy int64
	err := env.apiPool.QueryRow(t.Context(), "SELECT count(*) FROM desirelines.activity_connection_generations").Scan(&dummy)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Errorf("activity_connection_generations err = %v, want SQLSTATE 42501", err)
	}

	// Shared public reference table remains readable without tenant context.
	if cnt := queryIDsInTenantTx(t, env.apiPool, "", false,
		"SELECT count(*)::bigint FROM desirelines.regions"); len(cnt) != 1 || cnt[0] < 4 {
		t.Errorf("regions count = %v, want >= 4", cnt)
	}
}

func assertFailClosedContexts(t *testing.T, env *rlsTestEnv) {
	t.Helper()
	badSettings := []struct {
		name       string
		setContext bool
		value      string
	}{
		{"unset", false, ""},
		{"empty", true, ""},
		{"whitespace", true, "   "},
		{"unknown", true, "does-not-exist"},
		{"oversized", true, strings.Repeat("x", 300)},
		{"sqli_payload", true, "' OR '1'='1"},
		{"userA_with_padding", true, " " + tenantUserA + " "},
	}

	for _, tc := range badSettings {
		for _, tbl := range []string{"activities", "activity_routes", "activity_regions", "activity_external_ids"} {
			cnt := queryIDsInTenantTx(t, env.apiPool, tc.value, tc.setContext,
				fmt.Sprintf("SELECT count(*)::bigint FROM desirelines.%s", tbl))
			if !slices.Equal(cnt, []int64{0}) {
				t.Errorf("%s on %s returned %v rows, want [0]", tc.name, tbl, cnt)
			}
		}
	}
}

func assertPrivilegeEscalationBlocked(t *testing.T, env *rlsTestEnv) {
	t.Helper()
	ctx := t.Context()
	blockedStmts := []struct {
		name string
		sql  string
	}{
		{"set_dml_role", "SET LOCAL ROLE desirelines_dml_grp"},
		{"set_ddl_role", "SET LOCAL ROLE desirelines_ddl_grp"},
		{"disable_row_security_and_read", "SET LOCAL row_security = off; SELECT count(*) FROM desirelines.activities"},
		{"insert_activity", "INSERT INTO desirelines.activities (id, user_id, name, type, sport, start_date_local, year, distance, moving_time, elapsed_time, source) OVERRIDING SYSTEM VALUE VALUES (999999, 'x', 'x', 'Run', 'Run', '2024-01-01', 2024, 1, 1, 1, 'strava')"},
		{"update_activity", "UPDATE desirelines.activities SET name = 'pwn'"},
		{"delete_activity", "DELETE FROM desirelines.activities"},
		{"delete_route", "DELETE FROM desirelines.activity_routes"},
		{"delete_region_tag", "DELETE FROM desirelines.activity_regions"},
		{"delete_external_id", "DELETE FROM desirelines.activity_external_ids"},
	}
	for _, tc := range blockedStmts {
		tx, err := env.apiPool.Begin(ctx)
		if err != nil {
			t.Fatalf("%s begin: %v", tc.name, err)
		}
		_, execErr := tx.Exec(ctx, tc.sql)
		_ = tx.Rollback(ctx) //nolint:errcheck // tx already failed or rolling back after test
		var pgErr *pgconn.PgError
		if !errors.As(execErr, &pgErr) || pgErr.Code != "42501" {
			t.Errorf("%s: err = %v, want SQLSTATE 42501", tc.name, execErr)
		}
	}
}

func assertZeroWithoutContext(t *testing.T, pool *pgxpool.Pool, label string) {
	t.Helper()
	var pid int32
	var setting string
	var cnt int64
	if err := pool.QueryRow(t.Context(), `
		SELECT pg_backend_pid(),
		       COALESCE(current_setting('app.current_user_id', true), ''),
		       (SELECT count(*) FROM desirelines.activities)
	`).Scan(&pid, &setting, &cnt); err != nil {
		t.Fatalf("%s post-check: %v", label, err)
	}
	if setting != "" || cnt != 0 {
		t.Errorf("%s leaked context on reused connection (pid=%d): setting=%q count=%d, want empty/0",
			label, pid, setting, cnt)
	}
}

func assertOneConnectionPoolReuse(t *testing.T, env *rlsTestEnv, userAIDs, userBIDs []int64) {
	t.Helper()
	ctx := t.Context()

	var firstPID int32
	if err := env.apiPool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&firstPID); err != nil {
		t.Fatalf("get backend pid: %v", err)
	}

	// Alternate A -> B -> A on the single pooled connection.
	for range 3 {
		if got := queryIDsInTenantTx(t, env.apiPool, tenantUserA, true,
			"SELECT id FROM desirelines.activities ORDER BY id"); !slices.Equal(got, userAIDs) {
			t.Fatalf("reuse User A = %v, want %v", got, userAIDs)
		}
		assertZeroWithoutContext(t, env.apiPool, "after User A commit")

		if got := queryIDsInTenantTx(t, env.apiPool, tenantUserB, true,
			"SELECT id FROM desirelines.activities ORDER BY id"); !slices.Equal(got, userBIDs) {
			t.Fatalf("reuse User B = %v, want %v", got, userBIDs)
		}
		assertZeroWithoutContext(t, env.apiPool, "after User B commit")
	}

	var checkPID int32
	if err := env.apiPool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&checkPID); err != nil {
		t.Fatalf("recheck pid: %v", err)
	}
	if checkPID != firstPID {
		t.Fatalf("expected single reused backend pid=%d, got %d", firstPID, checkPID)
	}

	assertReuseAbortBoundaries(t, env.apiPool)
}

func assertReuseAbortBoundaries(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()

	// Boundary: explicit Rollback.
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("rollback boundary begin: %v", err)
	}
	if _, err = tx.Exec(ctx, "SELECT set_config('app.current_user_id', $1, true)", tenantUserA); err != nil {
		t.Fatalf("rollback boundary set_config: %v", err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback boundary rollback: %v", err)
	}
	assertZeroWithoutContext(t, pool, "after explicit rollback")

	// Boundary: SQL error inside transaction.
	tx, err = pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("sql-error boundary begin: %v", err)
	}
	if _, err = tx.Exec(ctx, "SELECT set_config('app.current_user_id', $1, true)", tenantUserA); err != nil {
		t.Fatalf("sql-error boundary set_config: %v", err)
	}
	if _, err = tx.Exec(ctx, "SELECT 1 / 0"); err == nil {
		t.Fatal("expected division-by-zero error")
	}
	_ = tx.Rollback(ctx) //nolint:errcheck // tx already aborted by SQL error
	assertZeroWithoutContext(t, pool, "after SQL error")

	// Boundary: context cancellation mid-transaction.
	cancelCtx, cancel := context.WithCancel(ctx)
	tx, err = pool.BeginTx(cancelCtx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("cancel boundary begin: %v", err)
	}
	if _, err = tx.Exec(cancelCtx, "SELECT set_config('app.current_user_id', $1, true)", tenantUserB); err != nil {
		t.Fatalf("cancel boundary set_config: %v", err)
	}
	cancel()
	_ = tx.Rollback(context.Background()) //nolint:errcheck // rollback after canceled context
	assertZeroWithoutContext(t, pool, "after canceled context")
}

func assertRepositoryUnderRLS(t *testing.T, env *rlsTestEnv, f *tenantFixtures) {
	t.Helper()
	ctx := t.Context()
	t.Setenv("DB_POOL_MAX_CONNS", "1")
	t.Setenv("DB_POOL_MIN_CONNS", "1")
	wrappedPool, err := postgres.NewPool(ctx, env.apiConnStr, slog.Default(), nil)
	if err != nil {
		t.Fatalf("NewPool as API role: %v", err)
	}
	noopHist, _ := otel.NoopProviders().Meter.Float64Histogram("test") //nolint:errcheck // no-op meter never fails
	repo := postgres.NewActivityRepository(wrappedPool, noopHist, nil)
	defer func() { _ = repo.Close() }() //nolint:errcheck // Close always returns nil

	if pingErr := repo.Ping(ctx); pingErr != nil {
		t.Fatalf("Ping as API role: %v", pingErr)
	}
	assertYearMetadataIsolation(t, repo)
	assertMetricsIsolation(t, repo)
	assertDailySummaryIsolation(t, repo, f)
	assertGetActivityByIDIsolation(t, repo, f)
	assertAggregateIsolation(t, repo)
	assertRegionSummaryIsolation(t, repo, f)
	assertMapDatasetIsolation(t, repo, f)
	assertHighZoomTileIsolation(t, repo, f)
	assertLowZoomTileIsolation(t, repo)

	cntA, cntErr := repo.CountUserActivities(ctx, tenantUserA)
	if cntErr != nil || cntA != 3 {
		t.Errorf("CountUserActivities(A) = (%d, %v), want (3, nil)", cntA, cntErr)
	}
	cntEmpty, emptyErr := repo.CountUserActivities(ctx, tenantUserEmpty)
	if emptyErr != nil || cntEmpty != 0 {
		t.Errorf("CountUserActivities(empty) = (%d, %v), want (0, nil)", cntEmpty, emptyErr)
	}
	if _, invalidErr := repo.CountUserActivities(ctx, ""); !errors.Is(invalidErr, postgres.ErrInvalidTenantID) {
		t.Errorf("CountUserActivities(empty string) err = %v, want ErrInvalidTenantID", invalidErr)
	}

	listA, listAErr := repo.ListActivities(ctx, repository.ActivityListFilter{UserID: tenantUserA, Limit: 10})
	if listAErr != nil || len(listA.Activities) != 3 {
		t.Errorf("ListActivities(A) len=%d err=%v, want 3, nil", len(listA.Activities), listAErr)
	}
	listB, listBErr := repo.ListActivities(ctx, repository.ActivityListFilter{UserID: tenantUserB, Limit: 10})
	if listBErr != nil || len(listB.Activities) != 3 {
		t.Errorf("ListActivities(B) len=%d err=%v, want 3, nil", len(listB.Activities), listBErr)
	}
}

// assertIndexedPlansUnderRLS seeds 20 tenants x 100 activities (2,000 rows,
// 5% selectivity per tenant) with routes, region tags, and external mappings,
// then runs EXPLAIN (ANALYZE, BUFFERS) as the RLS-enforced API role to confirm
// policy InitPlan filters are active and representative queries use indexes
// rather than scanning desirelines.activities sequentially.
func assertIndexedPlansUnderRLS(t *testing.T, env *rlsTestEnv) {
	t.Helper()
	ctx := t.Context()
	const tenantCount = 20
	const perTenant = 100
	const planUser = "plan-user-01"

	tx, err := env.adminPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin bulk seed: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed below

	planRegion := insertTestRegion(t, tx, "plan-region", "cbsa_metro")
	if _, err = tx.Exec(ctx, `
		WITH gs AS (
			SELECT g,
			       'plan-user-' || lpad((((g - 1) / $1::int) + 1)::text, 2, '0') AS uid,
			       (9100000000000::bigint + g) AS aid,
			       timestamp '2024-01-01 08:00:00' + (g * interval '2 hours') AS ts
			FROM generate_series(1, $1::int * $2::int) AS g
		),
		ins_a AS (
			INSERT INTO desirelines.activities (
				id, user_id, name, type, sport, start_date_local, year,
				distance, moving_time, elapsed_time, total_elevation_gain, source
			) OVERRIDING SYSTEM VALUE
			SELECT aid, uid, 'Plan ' || g, 'Run', 'Run', ts, 2024, 5000, 1500, 1600, 50, 'strava'
			FROM gs
			RETURNING id, user_id
		),
		ins_m AS (
			INSERT INTO desirelines.activity_external_ids (source, external_id, activity_id, external_owner_id)
			SELECT 'strava', id::text, id, user_id FROM ins_a
		),
		ins_r AS (
			INSERT INTO desirelines.activity_routes (activity_id, route)
			SELECT id, ST_GeomFromText($3, 4326) FROM ins_a
		)
		INSERT INTO desirelines.activity_regions (activity_id, region_id)
		SELECT id, $4 FROM ins_a
	`, perTenant, tenantCount, testRouteWKT, planRegion); err != nil {
		t.Fatalf("bulk seed for EXPLAIN: %v", err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatalf("commit bulk seed: %v", err)
	}

	for _, tbl := range []string{"activities", "activity_routes", "activity_regions", "activity_external_ids", "regions"} {
		if _, err = env.adminPool.Exec(ctx, "ANALYZE desirelines."+tbl); err != nil {
			t.Fatalf("ANALYZE %s: %v", tbl, err)
		}
	}

	txTileX, txTileY := tileXY(-30.0, 0.5, 10)
	explainQueries := []struct {
		name string
		sql  string
		args []any
	}{
		{
			name: "GetActivityByID",
			sql: `SELECT id, name,
					COALESCE((SELECT m.external_id FROM desirelines.activity_external_ids m
					          WHERE m.activity_id = activities.id AND m.source = activities.source
					          ORDER BY m.linked_at, m.external_id LIMIT 1), '')
				  FROM desirelines.activities
				  WHERE user_id = $1 AND id = $2`,
			args: []any{planUser, int64(9100000000001)},
		},
		{
			name: "ListActivities_Page",
			sql: `SELECT id, name,
					EXISTS (SELECT 1 FROM desirelines.activity_regions r WHERE r.activity_id = activities.id)
				  FROM desirelines.activities
				  WHERE user_id = $1
				  ORDER BY start_date_local DESC, id DESC
				  LIMIT 51`,
			args: []any{planUser},
		},
		{
			name: "GetYearMetadata",
			sql: `SELECT sport, SUM(distance), COUNT(*), MAX(updated_at)
				  FROM desirelines.activities
				  WHERE user_id = $1 AND year = $2
				  GROUP BY sport`,
			args: []any{planUser, 2024},
		},
		{
			name: "AggregateActivities",
			sql: `SELECT to_char(date_trunc('month', start_date_local), 'YYYY-MM'), sport, COUNT(*)
				  FROM desirelines.activities
				  LEFT JOIN desirelines.activity_routes ar ON ar.activity_id = activities.id
				  WHERE user_id = $1
				  GROUP BY 1, 2`,
			args: []any{planUser},
		},
		{
			name: "GetMapRegionSummary",
			sql: `SELECT re.id, COUNT(DISTINCT ar.activity_id)
				  FROM desirelines.activity_regions ar
				  JOIN desirelines.activities a ON a.id = ar.activity_id
				  JOIN desirelines.regions re ON re.id = ar.region_id
				  WHERE a.user_id = $1
				  GROUP BY re.id`,
			args: []any{planUser},
		},
		{
			name: "GetMapDataset",
			sql: `SELECT a.id, array_agg(DISTINCT ar.region_id ORDER BY ar.region_id)
				  FROM desirelines.activities a
				  JOIN desirelines.activity_regions ar ON ar.activity_id = a.id
				  LEFT JOIN LATERAL (
					  SELECT ST_XMin(rt.route) AS min_lng
					  FROM desirelines.activity_routes rt WHERE rt.activity_id = a.id
				  ) bb ON true
				  WHERE a.user_id = $1
				  GROUP BY a.id, bb.min_lng
				  ORDER BY a.start_date_local DESC, a.id DESC`,
			args: []any{planUser},
		},
		{
			name: "GetMapTile_HighZoom",
			sql: `WITH bounds AS (
					SELECT ST_TileEnvelope($1, $2, $3) AS env_3857,
					       ST_Transform(ST_TileEnvelope($1, $2, $3), 4326) AS env_4326
				  )
				  SELECT a.id
				  FROM desirelines.activity_routes ar
				  JOIN desirelines.activities a ON a.id = ar.activity_id
				  CROSS JOIN bounds
				  WHERE a.user_id = $4
				    AND ar.route && bounds.env_4326
				    AND ST_Intersects(ar.route, bounds.env_4326)
				    AND EXISTS (SELECT 1 FROM desirelines.activity_regions arg WHERE arg.activity_id = a.id)`,
			args: []any{10, txTileX, txTileY, planUser},
		},
	}

	for _, tc := range explainQueries {
		t.Run(tc.name, func(t *testing.T) {
			apiTx, beginErr := env.apiPool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
			if beginErr != nil {
				t.Fatalf("begin: %v", beginErr)
			}
			defer apiTx.Rollback(ctx) //nolint:errcheck // read-only explain tx

			if _, cfgErr := apiTx.Exec(ctx, "SELECT set_config('app.current_user_id', $1, true)", planUser); cfgErr != nil {
				t.Fatalf("set_config: %v", cfgErr)
			}
			rows, qErr := apiTx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+tc.sql, tc.args...)
			if qErr != nil {
				t.Fatalf("EXPLAIN %s: %v", tc.name, qErr)
			}
			var lines []string
			for rows.Next() {
				var line string
				if scanErr := rows.Scan(&line); scanErr != nil {
					rows.Close()
					t.Fatalf("scan plan line: %v", scanErr)
				}
				lines = append(lines, line)
			}
			rows.Close()
			plan := strings.Join(lines, "\n")
			t.Logf("%s plan:\n%s", tc.name, plan)

			if strings.Contains(plan, "Seq Scan on activities") {
				t.Errorf("%s fell back to Seq Scan on activities under RLS:\n%s", tc.name, plan)
			}
			if !strings.Contains(plan, "Index") {
				t.Errorf("%s plan used no index scan:\n%s", tc.name, plan)
			}
		})
	}
}
