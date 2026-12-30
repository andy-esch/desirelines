//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
	"github.com/andy-esch/desirelines/packages/apigateway/internal/health"
	"github.com/andy-esch/desirelines/packages/apigateway/repository"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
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
	qDB := pgx.Identifier{dbName}.Sanitize()
	qRole := pgx.Identifier{apiRole}.Sanitize()

	adminBase, err := pgx.Connect(ctx, baseConnStr)
	if err != nil {
		t.Fatalf("connect admin base: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = adminBase.Exec(cleanCtx, "DROP DATABASE IF EXISTS "+qDB+" WITH (FORCE)") //nolint:errcheck // best-effort test cleanup
		_, _ = adminBase.Exec(cleanCtx, "DROP ROLE IF EXISTS "+qRole)                   //nolint:errcheck // best-effort test cleanup
		_ = adminBase.Close(cleanCtx)                                                   //nolint:errcheck // best-effort test cleanup
	})

	if _, err = adminBase.Exec(ctx, "CREATE DATABASE "+qDB); err != nil {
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
		CREATE ROLE %s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS INHERIT PASSWORD '%s';
		GRANT desirelines_ro_grp TO %s;
		ALTER ROLE %s SET search_path = desirelines, extensions, public;
		GRANT CONNECT ON DATABASE %s TO %s;
	`, qRole, apiPass, qRole, qRole, qDB, qRole)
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

// assertRLSEnabledByMigrations fails if the migrations leave any protected table
// without RLS, so every later assertion exercises the schema that ships.
func (e *rlsTestEnv) assertRLSEnabledByMigrations(t *testing.T) {
	t.Helper()
	for _, tbl := range rlsProtectedTables {
		var enabled, forced bool
		if err := e.adminPool.QueryRow(t.Context(),
			"SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE oid = $1::text::regclass",
			"desirelines."+tbl).Scan(&enabled, &forced); err != nil {
			t.Fatalf("read RLS flags for %s: %v", tbl, err)
		}
		if !enabled || forced {
			t.Fatalf("%s: RLS enabled=%t forced=%t, want enabled without FORCE", tbl, enabled, forced)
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
// fails closed on missing/malformed context, blocks privilege escalation, keeps
// the 1-RTT pipelined poolBackend clean across error/cancel/panic boundaries on
// a 1-connection pool, and exercises real production SQL EXPLAIN plans.
func TestIntegration_RLS_AdversarialIsolation(t *testing.T) {
	env := setupRLSTestEnv(t, 1)
	f := env.seedTwoTenants(t)

	userAIDs := []int64{f.aSharedRun, f.aOnlyRide, f.aIndoorYoga}
	userBIDs := []int64{f.bSharedRun, f.bOnlySwim, f.bSecondRun}

	env.assertRLSEnabledByMigrations(t)

	t.Run("RawAdversarialQueries_AllTables", func(t *testing.T) {
		assertActivityAndChildTableIsolation(t, env, &f, userAIDs, userBIDs)
		assertDenyAndReferenceTables(t, env)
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

	t.Run("ReadinessTenantCanary_ActiveAndSimulatedMissingContext", func(t *testing.T) {
		assertReadinessTenantCanaryUnderRLS(t, env)
	})

	t.Run("ExplainAnalyze_ProductionQueriesUnderRLS", func(t *testing.T) {
		assertProductionPlansUnderRLS(t, env)
	})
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
	// Fences, tombstones, and connection bindings all deny SELECT to ro_grp (SQLSTATE 42501).
	for _, denyTbl := range []string{"activity_deletion_fences", "deleted_activities", "activity_connection_generations"} {
		var dummy int64
		err := env.apiPool.QueryRow(t.Context(), "SELECT count(*) FROM desirelines."+denyTbl).Scan(&dummy)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Errorf("desirelines.%s err = %v, want SQLSTATE 42501", denyTbl, err)
		}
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

	t.Setenv("DB_POOL_MAX_CONNS", "1")
	t.Setenv("DB_POOL_MIN_CONNS", "1")
	t.Setenv("DB_STATEMENT_TIMEOUT_MS", "25000")
	t.Setenv("DB_IDLE_IN_TXN_TIMEOUT_MS", "45000")
	wrappedPool, err := postgres.NewPool(ctx, env.apiConnStr, slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatalf("NewPool(MaxConns=1): %v", err)
	}
	noopHist, _ := otel.NoopProviders().Meter.Float64Histogram("test") //nolint:errcheck // no-op meter never fails
	repo := postgres.NewActivityRepository(wrappedPool, noopHist, nil)
	defer func() { _ = repo.Close() }() //nolint:errcheck // Close always returns nil

	var firstPID int32
	if err = wrappedPool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&firstPID); err != nil {
		t.Fatalf("get backend pid: %v", err)
	}

	// Verify transaction-local timeouts apply inside the 1-RTT pipelined batch
	// by asserting both GUCs match our configured env values (25s / 45s).
	if err = postgres.ExecTenantProbeForTest(ctx, repo, tenantUserA,
		`SELECT 1 / CASE WHEN current_setting('statement_timeout') = '25s'
		                  AND current_setting('idle_in_transaction_session_timeout') = '45s'
		                 THEN 1 ELSE 0 END`,
		nil, nil,
	); err != nil {
		t.Fatalf("transaction-local timeout assertion inside 1-RTT batch failed: %v", err)
	}

	// Alternate A -> B -> A through the real 1-RTT poolBackend on the single connection.
	for range 3 {
		cntA, errA := repo.CountUserActivities(ctx, tenantUserA)
		if errA != nil || cntA != len(userAIDs) {
			t.Fatalf("reuse CountUserActivities(A) = (%d, %v), want (%d, nil)", cntA, errA, len(userAIDs))
		}
		assertZeroWithoutContext(t, wrappedPool.Pool, "after User A pipelined batch")

		cntB, errB := repo.CountUserActivities(ctx, tenantUserB)
		if errB != nil || cntB != len(userBIDs) {
			t.Fatalf("reuse CountUserActivities(B) = (%d, %v), want (%d, nil)", cntB, errB, len(userBIDs))
		}
		assertZeroWithoutContext(t, wrappedPool.Pool, "after User B pipelined batch")
	}

	var checkPID int32
	if err = wrappedPool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&checkPID); err != nil {
		t.Fatalf("recheck pid: %v", err)
	}
	if checkPID != firstPID {
		t.Fatalf("expected single reused backend pid=%d, got %d", firstPID, checkPID)
	}

	assertPoolBackendAbortBoundaries(t, wrappedPool.Pool, repo, len(userBIDs))
}

func assertPoolBackendAbortBoundaries(t *testing.T, pool *pgxpool.Pool, repo *postgres.ActivityRepository, wantBCount int) {
	t.Helper()
	ctx := t.Context()

	// Boundary 1: SQL error inside real 1-RTT pipelined poolBackend.
	if err := postgres.ExecTenantProbeForTest(ctx, repo, tenantUserA, "SELECT 1 / 0", nil, nil); err == nil {
		t.Fatal("expected division-by-zero error")
	}
	assertZeroWithoutContext(t, pool, "after poolBackend SQL error")

	// Boundary 2: context cancellation mid-scan inside real poolBackend.
	cancelCtx, cancel := context.WithCancel(ctx)
	err := postgres.ExecTenantProbeForTest(cancelCtx, repo, tenantUserA,
		"SELECT id FROM desirelines.activities", nil,
		func() error {
			cancel()
			return cancelCtx.Err()
		},
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel probe err = %v, want context.Canceled", err)
	}
	assertZeroWithoutContext(t, pool, "after poolBackend canceled context")

	// Boundary 3: recovered panic inside scan callback on the 1-connection pool.
	// If deferred cleanup missed br.Close()/ROLLBACK/Release(), the next call on
	// MaxConns=1 would deadlock or leak tenant A's context.
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = postgres.ExecTenantProbeForTest(ctx, repo, tenantUserA, //nolint:errcheck // panics before returning
			"SELECT id FROM desirelines.activities", nil,
			func() error {
				//nolint:forbidigo // intentional panic to verify 1-conn pool cleanup
				panic("simulated scan panic")
			},
		)
	}()
	if recovered != "simulated scan panic" {
		t.Fatalf("recovered = %v, want simulated scan panic", recovered)
	}
	assertZeroWithoutContext(t, pool, "after poolBackend panic")

	// Confirm the 1-connection pool still serves tenant B cleanly afterward.
	gotB, errB := repo.CountUserActivities(ctx, tenantUserB)
	if errB != nil || gotB != wantBCount {
		t.Fatalf("post-panic CountUserActivities(B) = (%d, %v), want (%d, nil)", gotB, errB, wantBCount)
	}
}

func assertRepositoryUnderRLS(t *testing.T, env *rlsTestEnv, f *tenantFixtures) {
	t.Helper()
	ctx := t.Context()
	t.Setenv("DB_POOL_MAX_CONNS", "1")
	t.Setenv("DB_POOL_MIN_CONNS", "1")
	wrappedPool, err := postgres.NewPool(ctx, env.apiConnStr, slog.New(slog.DiscardHandler), nil)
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
	assertListActivitiesReadOnlyIsolation(t, repo, f)

	// Adversarial UserID inputs through repository methods must fail closed.
	for _, badUID := range []string{"", "   ", " " + tenantUserA + " ", tenantUserA + "\n"} {
		if _, invErr := repo.GetActivityByID(ctx, badUID, f.aSharedRun); !errors.Is(invErr, postgres.ErrInvalidTenantID) {
			t.Errorf("GetActivityByID(%q) err = %v, want ErrInvalidTenantID", badUID, invErr)
		}
		if _, invErr := repo.ListActivities(ctx, repository.ActivityListFilter{UserID: badUID, Limit: 5}); !errors.Is(invErr, postgres.ErrInvalidTenantID) {
			t.Errorf("ListActivities(%q) err = %v, want ErrInvalidTenantID", badUID, invErr)
		}
	}
	// Syntactically valid SQLi string passes validateTenantID but returns 0 rows (parameterized).
	sqliList, sqliErr := repo.ListActivities(ctx, repository.ActivityListFilter{UserID: "' OR '1'='1", Limit: 10})
	if sqliErr != nil || len(sqliList.Activities) != 0 {
		t.Errorf("SQLi UserID ListActivities = (%d rows, %v), want (0, nil)", len(sqliList.Activities), sqliErr)
	}
}

// assertReadinessTenantCanaryUnderRLS proves against real active PostgreSQL RLS:
//  1. With the real production poolBackend, /ready returns 200 (tenant_read=healthy)
//     for a seeded canary account with activities and routes, with zero error logs.
//  2. With a simulated missing tenant context (omitting set_config), /ready
//     returns 503 (tenant_read=unhealthy) and emits the monitored ERROR
//     postgres_tenant_rls_error event (reason=readiness_canary_empty) without
//     leaking the canary UID.
//  3. An account with zero activities continues to return empty results cleanly
//     without triggering any RLS or canary error logs.
func assertReadinessTenantCanaryUnderRLS(t *testing.T, env *rlsTestEnv) {
	t.Helper()
	ctx := t.Context()

	t.Run("healthy under active RLS with production poolBackend", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := gcplog.NewWithOptions(gcplog.Options{Writer: &logBuf})
		pool, err := postgres.NewPool(ctx, env.apiConnStr, logger, nil)
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}
		repo := postgres.NewActivityRepository(pool, nil, nil)
		defer func() { _ = repo.Close() }() //nolint:errcheck // Close always returns nil

		h := health.NewHandlerWithOptions(repo, logger, health.DefaultHealthCheckTimeout, 0).
			WithTenantCanary(repo, tenantUserA)
		rec := httptest.NewRecorder()
		h.HandleReady(rec, httptest.NewRequest(http.MethodGet, "/ready", nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("/ready status = %d, want 200; body=%s logs=%s", rec.Code, rec.Body.String(), logBuf.String())
		}
		var body health.Response
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal /ready body: %v", err)
		}
		if body.Database != health.StatusHealthy || body.TenantRead != health.StatusHealthy {
			t.Errorf("/ready body = %+v, want database=healthy tenant_read=healthy", body)
		}
		if strings.Contains(logBuf.String(), health.LogEventTenantRLSError) {
			t.Errorf("unexpected RLS error log on healthy canary: %s", logBuf.String())
		}
		if !strings.Contains(logBuf.String(), health.LogEventReadinessCanaryHealthy) {
			t.Errorf("missing expected %q INFO event on healthy canary: %s", health.LogEventReadinessCanaryHealthy, logBuf.String())
		}
		if strings.Contains(logBuf.String(), tenantUserA) {
			t.Errorf("healthy canary log leaked canary UID %q: %s", tenantUserA, logBuf.String())
		}
	})

	t.Run("simulated missing tenant context triggers 503 and monitored ERROR event", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := gcplog.NewWithOptions(gcplog.Options{Writer: &logBuf})
		pool, err := postgres.NewPool(ctx, env.apiConnStr, logger, nil)
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}
		unscopedRepo := postgres.NewUnscopedPoolRepositoryForTest(pool)
		defer func() { _ = unscopedRepo.Close() }() //nolint:errcheck // Close always returns nil

		h := health.NewHandlerWithOptions(unscopedRepo, logger, health.DefaultHealthCheckTimeout, 0).
			WithTenantCanary(unscopedRepo, tenantUserA)
		rec := httptest.NewRecorder()
		h.HandleReady(rec, httptest.NewRequest(http.MethodGet, "/ready", nil))

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("/ready status = %d, want 503; body=%s", rec.Code, rec.Body.String())
		}
		var body health.Response
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal /ready body: %v", err)
		}
		if body.Database != health.StatusHealthy || body.TenantRead != health.StatusUnhealthy {
			t.Errorf("/ready body = %+v, want database=healthy tenant_read=unhealthy", body)
		}
		if strings.Contains(logBuf.String(), tenantUserA) {
			t.Errorf("canary error log leaked canary UID %q: %s", tenantUserA, logBuf.String())
		}
		found := false
		for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
			if line == "" {
				continue
			}
			var entry map[string]any
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				continue
			}
			if entry["event"] == health.LogEventTenantRLSError &&
				entry["reason"] == health.ReasonReadinessCanaryEmpty &&
				entry["operation"] == health.OperationReadinessCanary &&
				entry["severity"] == "ERROR" &&
				entry["has_activities"] == false &&
				entry["has_routes"] == false &&
				entry["has_external_ids"] == false {
				found = true
			}
		}
		if !found {
			t.Errorf("missing expected monitored ERROR log event in: %s", logBuf.String())
		}
	})

	t.Run("revoked activity_external_ids SELECT fails immediately with single 42501 ERROR and no retry", func(t *testing.T) {
		if _, err := env.adminPool.Exec(ctx, "REVOKE SELECT ON desirelines.activity_external_ids FROM desirelines_ro_grp"); err != nil {
			t.Fatalf("revoke SELECT on activity_external_ids: %v", err)
		}
		t.Cleanup(func() {
			_, _ = env.adminPool.Exec(context.Background(), "GRANT SELECT ON desirelines.activity_external_ids TO desirelines_ro_grp")
		})

		var logBuf bytes.Buffer
		logger := gcplog.NewWithOptions(gcplog.Options{Writer: &logBuf})
		pool, err := postgres.NewPool(ctx, env.apiConnStr, logger, nil)
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}
		repo := postgres.NewActivityRepository(pool, nil, nil)
		defer func() { _ = repo.Close() }() //nolint:errcheck // Close always returns nil

		h := health.NewHandlerWithOptions(repo, logger, health.DefaultHealthCheckTimeout, 0).
			WithTenantCanary(repo, tenantUserA)
		rec := httptest.NewRecorder()
		h.HandleReady(rec, httptest.NewRequest(http.MethodGet, "/ready", nil))

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("/ready status = %d, want 503; body=%s", rec.Code, rec.Body.String())
		}
		var body health.Response
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal /ready body: %v", err)
		}
		if body.Database != health.StatusHealthy || body.TenantRead != health.StatusUnhealthy {
			t.Errorf("/ready body = %+v, want database=healthy tenant_read=unhealthy", body)
		}
		if strings.Contains(logBuf.String(), tenantUserA) {
			t.Errorf("42501 log leaked canary UID %q: %s", tenantUserA, logBuf.String())
		}
		rls42501Count := 0
		dbUnhealthyCount := 0
		for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
			if line == "" {
				continue
			}
			var entry map[string]any
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				continue
			}
			if entry["event"] == health.LogEventTenantRLSError && entry["reason"] == "postgres_42501" {
				rls42501Count++
			}
			if entry["event"] == health.LogEventReadinessDBUnhealthy {
				dbUnhealthyCount++
			}
		}
		if rls42501Count != 1 || dbUnhealthyCount != 0 {
			t.Errorf("events = (rls42501=%d, dbUnhealthy=%d), want (1, 0); logs: %s",
				rls42501Count, dbUnhealthyCount, logBuf.String())
		}
	})

	t.Run("normal account with zero activities does not trigger canary alert", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := gcplog.NewWithOptions(gcplog.Options{Writer: &logBuf})
		pool, err := postgres.NewPool(ctx, env.apiConnStr, logger, nil)
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}
		repo := postgres.NewActivityRepository(pool, nil, nil)
		defer func() { _ = repo.Close() }() //nolint:errcheck // Close always returns nil

		listResp, err := repo.ListActivities(ctx, repository.ActivityListFilter{UserID: tenantUserEmpty, Limit: 10})
		if err != nil || len(listResp.Activities) != 0 {
			t.Fatalf("empty account ListActivities = (%v, %v), want 0 rows nil err", listResp, err)
		}
		dataset, err := repo.GetMapDataset(ctx, tenantUserEmpty)
		if err != nil || len(dataset) != 0 {
			t.Fatalf("empty account GetMapDataset = (%d, %v), want 0 rows nil err", len(dataset), err)
		}
		if strings.Contains(logBuf.String(), health.LogEventTenantRLSError) {
			t.Errorf("empty account read emitted RLS error event: %s", logBuf.String())
		}
	})
}

// assertProductionPlansUnderRLS seeds 20 tenants x 100 activities with
// scattered geometries across distinct tiles and regions, executes EVERY real
// ActivityRepository method through NewCapturingPoolRepository to capture exact
// production SQL + bind args (zero hand-copied SQL), and runs
// EXPLAIN (ANALYZE, BUFFERS) on each captured query as the RLS-enforced API role.
func assertProductionPlansUnderRLS(t *testing.T, env *rlsTestEnv) {
	t.Helper()
	ctx := t.Context()
	const tenantCount = 20
	const perTenant = 100
	const planUser = "plan-user-01"

	seedScatteredPlanDataset(t, env, tenantCount, perTenant)

	wrappedPool, err := postgres.NewPool(ctx, env.apiConnStr, slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatalf("NewPool for plan capture: %v", err)
	}
	repo, captured := postgres.NewCapturingPoolRepository(wrappedPool)
	defer func() { _ = repo.Close() }() //nolint:errcheck // Close always returns nil

	// Drive real repository methods to capture exact production SQL + args.
	queryNames := captureAllProductionQueries(t, repo, planUser)
	queries := captured()
	if len(queries) != len(queryNames) {
		t.Fatalf("captured %d queries, expected %d", len(queries), len(queryNames))
	}

	for i, q := range queries {
		name := queryNames[i]
		t.Run(name, func(t *testing.T) {
			plan := explainCapturedQuery(t, env.apiPool, q)
			t.Logf("%s plan:\n%s", name, plan)

			if !strings.Contains(plan, "InitPlan") {
				t.Errorf("%s plan missing InitPlan for RLS tenant setting:\n%s", name, plan)
			}
			// Every query must reach only the tenant's rows through an index on
			// activities. Map tiles cannot use idx_activity_routes_geom under
			// RLS (PostGIS && is not LEAKPROOF), so without this they could
			// degrade to scanning every tenant's routes.
			for _, table := range []string{"activities", "activity_routes", "activity_regions", "activity_external_ids"} {
				if strings.Contains(plan, "Seq Scan on "+table) {
					t.Errorf("%s fell back to Seq Scan on %s under RLS:\n%s", name, table, plan)
				}
			}
			if !strings.Contains(plan, "idx_activities_user_date") && !strings.Contains(plan, "activities_pkey") {
				t.Errorf("%s did not use idx_activities_user_date or activities_pkey:\n%s", name, plan)
			}
			if strings.HasPrefix(name, "CheckTenantCanary") && strings.Count(plan, "idx_activities_user_date") < 3 {
				t.Errorf("%s must drive all 3 branches from idx_activities_user_date (found %d):\n%s",
					name, strings.Count(plan, "idx_activities_user_date"), plan)
			}
		})
	}
}

func seedScatteredPlanDataset(t *testing.T, env *rlsTestEnv, tenantCount, perTenant int) {
	t.Helper()
	ctx := t.Context()
	tx, err := env.adminPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin bulk seed: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed below

	regionA := insertTestRegion(t, tx, "plan-region-a", "cbsa_metro")
	regionB := insertTestRegion(t, tx, "plan-region-b", "county")
	// Scatter each route to a distinct small segment inside [-31..-29, -1..1]
	// so spatial tile predicates have realistic selectivity instead of 100%.
	if _, err = tx.Exec(ctx, `
		WITH gs AS (
			SELECT g,
			       'plan-user-' || lpad((((g - 1) / $1::int) + 1)::text, 2, '0') AS uid,
			       (9100000000000::bigint + g) AS aid,
			       timestamp '2024-01-01 08:00:00' + (g * interval '2 hours') AS ts,
			       -30.9 + ((g % 180) * 0.01) AS lng,
			       -0.9  + (((g / 180) % 180) * 0.01) AS lat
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
			SELECT gs.aid,
			       ST_Multi(ST_SetSRID(ST_MakeLine(ST_MakePoint(gs.lng, gs.lat), ST_MakePoint(gs.lng + 0.005, gs.lat + 0.005)), 4326))
			FROM gs
		)
		INSERT INTO desirelines.activity_regions (activity_id, region_id)
		SELECT id, CASE WHEN id % 2 = 0 THEN $3::bigint ELSE $4::bigint END FROM ins_a
	`, perTenant, tenantCount, regionA, regionB); err != nil {
		t.Fatalf("bulk seed for EXPLAIN: %v", err)
	}
	// Seed an indoor-heavy tenant: 1 older geo-tagged activity followed by 200
	// recent indoor/untagged activities with no routes or regions, to exercise
	// CheckTenantCanary walking recent non-geographic rows on idx_activities_user_date.
	if _, err = tx.Exec(ctx, `
		WITH old_geo AS (
			INSERT INTO desirelines.activities (
				id, user_id, name, type, sport, start_date_local, year,
				distance, moving_time, elapsed_time, total_elevation_gain, source
			) OVERRIDING SYSTEM VALUE
			VALUES (9200000000001, 'plan-user-indoor-heavy', 'Old Outdoor', 'Run', 'Run',
				timestamp '2024-01-01 08:00:00', 2024, 5000, 1500, 1600, 50, 'strava')
			RETURNING id, user_id
		),
		old_ext AS (
			INSERT INTO desirelines.activity_external_ids (source, external_id, activity_id, external_owner_id)
			SELECT 'strava', id::text, id, user_id FROM old_geo
		),
		old_route AS (
			INSERT INTO desirelines.activity_routes (activity_id, route)
			SELECT id, ST_Multi(ST_SetSRID(ST_MakeLine(ST_MakePoint(-30.5, -0.5), ST_MakePoint(-30.49, -0.49)), 4326))
			FROM old_geo
		),
		old_region AS (
			INSERT INTO desirelines.activity_regions (activity_id, region_id)
			SELECT id, $1::bigint FROM old_geo
		)
		INSERT INTO desirelines.activities (
			id, user_id, name, type, sport, start_date_local, year,
			distance, moving_time, elapsed_time, total_elevation_gain, source, trainer
		) OVERRIDING SYSTEM VALUE
		SELECT 9200000000001 + g, 'plan-user-indoor-heavy', 'Indoor ' || g, 'Ride', 'VirtualRide',
			timestamp '2024-06-01 08:00:00' + (g * interval '1 hour'), 2024, 10000, 1800, 1800, 0, 'strava', true
		FROM generate_series(1, 200) AS g
	`, regionA); err != nil {
		t.Fatalf("seed indoor-heavy tenant for EXPLAIN: %v", err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatalf("commit bulk seed: %v", err)
	}

	for _, tbl := range []string{"activities", "activity_routes", "activity_regions", "activity_external_ids", "regions"} {
		if _, err = env.adminPool.Exec(ctx, "ANALYZE desirelines."+tbl); err != nil {
			t.Fatalf("ANALYZE %s: %v", tbl, err)
		}
	}
}

func captureAllProductionQueries(t *testing.T, repo *postgres.ActivityRepository, planUser string) []string {
	t.Helper()
	ctx := t.Context()

	if _, err := repo.GetActivityByID(ctx, planUser, 9100000000001); err != nil {
		t.Fatalf("capture GetActivityByID: %v", err)
	}
	firstPage, err := repo.ListActivities(ctx, repository.ActivityListFilter{UserID: planUser, Limit: 25})
	if err != nil || firstPage.NextCursor == nil {
		t.Fatalf("capture ListActivities page 1: err=%v cursor=%v", err, firstPage)
	}
	if _, err = repo.ListActivities(ctx, repository.ActivityListFilter{
		UserID: planUser, Limit: 25, Cursor: decodeListCursor(t, *firstPage.NextCursor),
	}); err != nil {
		t.Fatalf("capture ListActivities page 2: %v", err)
	}
	if _, err = repo.GetYearMetadata(ctx, planUser, 2024); err != nil {
		t.Fatalf("capture GetYearMetadata: %v", err)
	}
	if _, err = repo.GetMultiSportMetricsByDateRange(ctx, planUser, "2024-01-01", "2024-03-31", []string{"Run"}); err != nil {
		t.Fatalf("capture GetMultiSportMetricsByDateRange: %v", err)
	}
	if _, err = repo.GetMultiSportDailySummaryByDateRange(ctx, planUser, "2024-01-01", "2024-03-31", []string{"Run"}); err != nil {
		t.Fatalf("capture GetMultiSportDailySummaryByDateRange: %v", err)
	}
	if _, err = repo.AggregateActivities(ctx, repository.ActivityAggregateFilter{UserID: planUser}); err != nil {
		t.Fatalf("capture AggregateActivities: %v", err)
	}
	if _, err = repo.GetMapRegionSummary(ctx, planUser); err != nil {
		t.Fatalf("capture GetMapRegionSummary: %v", err)
	}
	if _, err = repo.GetMapDataset(ctx, planUser); err != nil {
		t.Fatalf("capture GetMapDataset: %v", err)
	}
	hx, hy := tileXY(-30.5, -0.5, 12)
	if _, err = repo.GetMapTile(ctx, planUser, 12, hx, hy); err != nil {
		t.Fatalf("capture GetMapTile high-zoom: %v", err)
	}
	lx, ly := tileXY(-30.5, -0.5, 4)
	if _, err = repo.GetMapTile(ctx, planUser, 4, lx, ly); err != nil {
		t.Fatalf("capture GetMapTile low-zoom: %v", err)
	}
	if hasAct, hasRoutes, hasExt, err := repo.CheckTenantCanary(ctx, planUser); err != nil || !hasAct || !hasRoutes || !hasExt {
		t.Fatalf("capture CheckTenantCanary: (%v, %v, %v, %v), want (true, true, true, nil)", hasAct, hasRoutes, hasExt, err)
	}
	if hasAct, hasRoutes, hasExt, err := repo.CheckTenantCanary(ctx, "plan-user-indoor-heavy"); err != nil || !hasAct || !hasRoutes || !hasExt {
		t.Fatalf("capture CheckTenantCanary(indoor-heavy): (%v, %v, %v, %v), want (true, true, true, nil)", hasAct, hasRoutes, hasExt, err)
	}
	if hasAct, hasRoutes, hasExt, err := repo.CheckTenantCanary(ctx, "plan-user-empty"); err != nil || hasAct || hasRoutes || hasExt {
		t.Fatalf("capture CheckTenantCanary(empty): (%v, %v, %v, %v), want (false, false, false, nil)", hasAct, hasRoutes, hasExt, err)
	}

	return []string{
		"GetActivityByID",
		"ListActivities_Page1",
		"ListActivities_CursorPage2",
		"GetYearMetadata",
		"GetMultiSportMetricsByDateRange",
		"GetMultiSportDailySummaryByDateRange",
		"AggregateActivities",
		"GetMapRegionSummary",
		"GetMapDataset",
		"GetMapTile_HighZoomLines",
		"GetMapTile_LowZoomPoints",
		"CheckTenantCanary",
		"CheckTenantCanary_IndoorHeavyTail",
		"CheckTenantCanary_NoMatchTenant",
	}
}

func explainCapturedQuery(t *testing.T, pool *pgxpool.Pool, q postgres.CapturedQuery) string {
	t.Helper()
	ctx := t.Context()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("begin explain tx: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only explain tx

	if _, err = tx.Exec(ctx, "SELECT set_config('app.current_user_id', $1, true)", q.UserID); err != nil {
		t.Fatalf("set_config for explain: %v", err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+q.SQL, q.Args...)
	if err != nil {
		t.Fatalf("EXPLAIN failed: %v", err)
	}
	defer rows.Close()

	var lines []string
	for rows.Next() {
		var line string
		if scanErr := rows.Scan(&line); scanErr != nil {
			t.Fatalf("scan plan line: %v", scanErr)
		}
		lines = append(lines, line)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		t.Fatalf("rows err: %v", rowsErr)
	}
	return strings.Join(lines, "\n")
}
