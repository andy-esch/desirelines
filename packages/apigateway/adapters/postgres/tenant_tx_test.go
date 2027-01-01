package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/repository"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestValidateTenantID(t *testing.T) {
	valid := []string{
		"123456789",
		"uid-indep-nonnumeric-b9f2",
		strings.Repeat("a", maxTenantIDRunes),
	}
	for _, id := range valid {
		if err := validateTenantID(id); err != nil {
			t.Errorf("validateTenantID(%q) = %v, want nil", id, err)
		}
	}

	invalid := []struct {
		name string
		id   string
	}{
		{"empty", ""},
		{"spaces only", "   "},
		{"leading space", " user-1"},
		{"trailing space", "user-1 "},
		{"newline", "user-1\n"},
		{"tab", "user\t1"},
		{"nul byte", "user\x001"},
		{"del char", "user\x7f1"},
		{"invalid utf8", string([]byte{0xff, 0xfe})},
		{"too long", strings.Repeat("a", maxTenantIDRunes+1)},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateTenantID(tc.id); !errors.Is(err, ErrInvalidTenantID) {
				t.Errorf("validateTenantID(%q) = %v, want ErrInvalidTenantID", tc.id, err)
			}
		})
	}
}

func TestBuildSetConfigQuery(t *testing.T) {
	t.Run("tenant and both timeouts", func(t *testing.T) {
		sql, args := buildSetConfigQuery("uid-1", 30000, 60000)
		wantSQL := "SELECT set_config('app.current_user_id', $1, true), set_config('statement_timeout', $2, true), set_config('idle_in_transaction_session_timeout', $3, true)"
		if sql != wantSQL {
			t.Errorf("sql = %q, want %q", sql, wantSQL)
		}
		if !slices.Equal(args, []any{"uid-1", "30000", "60000"}) {
			t.Errorf("args = %v, want [uid-1 30000 60000]", args)
		}
	})

	t.Run("timeouts disabled", func(t *testing.T) {
		sql, args := buildSetConfigQuery("uid-1", 0, 0)
		if sql != setTenantConfigBaseSQL {
			t.Errorf("sql = %q, want %q", sql, setTenantConfigBaseSQL)
		}
		if !slices.Equal(args, []any{"uid-1"}) {
			t.Errorf("args = %v, want [uid-1]", args)
		}
	})

	t.Run("idle timeout only", func(t *testing.T) {
		sql, args := buildSetConfigQuery("uid-1", 0, 45000)
		wantSQL := "SELECT set_config('app.current_user_id', $1, true), set_config('idle_in_transaction_session_timeout', $2, true)"
		if sql != wantSQL {
			t.Errorf("sql = %q, want %q", sql, wantSQL)
		}
		if !slices.Equal(args, []any{"uid-1", "45000"}) {
			t.Errorf("args = %v, want [uid-1 45000]", args)
		}
	})
}

func newGCPRecordingLogger(t *testing.T) (*slog.Logger, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	return gcplog.NewWithOptions(gcplog.Options{
		Level:  slog.LevelDebug,
		Writer: buf,
	}), buf
}

func assertTenantRLSErrorFlag(t *testing.T, err error, want bool) {
	t.Helper()
	var rlsErr interface{ IsTenantRLSError() bool }
	got := errors.As(err, &rlsErr) && rlsErr.IsTenantRLSError()
	if got != want {
		t.Fatalf("IsTenantRLSError(%v) = %v, want %v", err, got, want)
	}
}

func assertSingleRLSErrorRecord(t *testing.T, buf *bytes.Buffer, secretUID, wantReason, wantOp string) map[string]any {
	t.Helper()
	if strings.Contains(buf.String(), secretUID) {
		t.Errorf("log output leaked raw tenant ID %q: %s", secretUID, buf.String())
	}
	records := decodeRecords(t, buf)
	if len(records) != 1 {
		t.Fatalf("expected 1 log record, got %d: %+v", len(records), records)
	}
	rec := records[0]
	if rec["severity"] != "ERROR" || rec["event"] != tenantRLSErrorLogEvent || rec["reason"] != wantReason || rec["operation"] != wantOp {
		t.Errorf("unexpected RLS error log contract: got %+v, want severity=ERROR event=%q reason=%q operation=%q",
			rec, tenantRLSErrorLogEvent, wantReason, wantOp)
	}
	return rec
}

func TestQueryTenantRows_ValidationAndStructuredLogging(t *testing.T) {
	t.Run("rejects invalid tenant ID before touching backend and emits monitored event without PII", func(t *testing.T) {
		logger, buf := newGCPRecordingLogger(t)
		backend := &fakeBackend{}
		repo := newActivityRepositoryWithBackend(backend)
		repo.logger = logger

		paddedBadUID := " canary-bad-uid "
		err := repo.queryTenantRows(context.Background(), paddedBadUID, "test_op", "SELECT 1", nil, func(_ rowScanner) error {
			t.Fatal("scan must not run for invalid tenant ID")
			return nil
		})
		if !errors.Is(err, ErrInvalidTenantID) {
			t.Fatalf("err = %v, want ErrInvalidTenantID", err)
		}
		if len(backend.calls) != 0 {
			t.Errorf("backend called %d times, want 0", len(backend.calls))
		}
		assertSingleRLSErrorRecord(t, buf, "canary-bad-uid", tenantRLSReasonInvalidCtx, "test_op")
	})

	t.Run("logs set_config failure with monitored event contract without leaking tenant ID", func(t *testing.T) {
		logger, buf := newGCPRecordingLogger(t)
		wantErr := fmt.Errorf("%w: %w", errSetTenantContext, &pgconn.PgError{
			Code:    "22023",
			Message: "invalid value for parameter uid-secret-setcfg",
		})
		backend := &fakeBackend{
			rowsFn: func(_ context.Context, _, _ string, _ []any) (pgx.Rows, error) {
				return nil, wantErr
			},
		}
		repo := newActivityRepositoryWithBackend(backend)
		repo.logger = logger

		err := repo.queryTenantRows(context.Background(), "uid-secret-setcfg", "test_setcfg", "SELECT 1", nil, func(_ rowScanner) error {
			return nil
		})
		if !errors.Is(err, errSetTenantContext) {
			t.Fatalf("err = %v, want errSetTenantContext", err)
		}
		assertTenantRLSErrorFlag(t, err, true)
		assertSingleRLSErrorRecord(t, buf, "uid-secret-setcfg", tenantRLSReasonSetCtxFailed, "test_setcfg")
	})

	t.Run("does not emit RLS error alert when set_config fails due to cancellation or timeout", func(t *testing.T) {
		cases := []struct {
			name string
			ctx  func() context.Context
			err  error
		}{
			{
				name: "context canceled",
				ctx: func() context.Context {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					return ctx
				},
				err: fmt.Errorf("%w: %w", errSetTenantContext, context.Canceled),
			},
			{
				name: "deadline exceeded",
				ctx:  context.Background,
				err:  fmt.Errorf("%w: %w", errSetTenantContext, context.DeadlineExceeded),
			},
			{
				name: "postgres query_canceled 57014",
				ctx:  context.Background,
				err: fmt.Errorf("%w: %w", errSetTenantContext, &pgconn.PgError{
					Code:    pgErrQueryCanceled,
					Message: "canceling statement due to statement timeout",
				}),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				logger, buf := newGCPRecordingLogger(t)
				backend := &fakeBackend{
					rowsFn: func(_ context.Context, _, _ string, _ []any) (pgx.Rows, error) {
						return nil, tc.err
					},
				}
				repo := newActivityRepositoryWithBackend(backend)
				repo.logger = logger

				if err := repo.queryTenantRows(tc.ctx(), "uid-cancel-test", "route_tile", "SELECT 1", nil, func(_ rowScanner) error {
					return nil
				}); !errors.Is(err, errSetTenantContext) {
					t.Fatalf("err = %v, want errSetTenantContext", err)
				}
				if buf.Len() != 0 {
					t.Errorf("expected no RLS error log on %s, got: %s", tc.name, buf.String())
				}
			})
		}
	})

	t.Run("logs SQLSTATE 42501 once even when wrapped in errSetTenantContext", func(t *testing.T) {
		logger, buf := newGCPRecordingLogger(t)
		pg42501 := &pgconn.PgError{
			Code:      pgErrInsufficientPrivilege,
			Message:   "permission denied for function set_config",
			TableName: "",
		}
		wantErr := fmt.Errorf("%w: %w", errSetTenantContext, pg42501)
		backend := &fakeBackend{
			rowsFn: func(_ context.Context, _, _ string, _ []any) (pgx.Rows, error) {
				return nil, wantErr
			},
		}
		repo := newActivityRepositoryWithBackend(backend)
		repo.logger = logger

		err := repo.queryTenantRows(context.Background(), "uid-secret-42501-setcfg", "list", "SELECT 1", nil, func(_ rowScanner) error {
			return nil
		})
		if !errors.Is(err, pg42501) {
			t.Fatalf("err = %v, want %v", err, pg42501)
		}
		rec := assertSingleRLSErrorRecord(t, buf, "uid-secret-42501-setcfg", tenantRLSReasonPostgres42501, "list")
		if rec["pg_code"] != "42501" {
			t.Errorf("unexpected pg_code: %+v", rec)
		}
	})

	t.Run("logs SQLSTATE 42501 with monitored event contract and table metadata without leaking tenant ID", func(t *testing.T) {
		logger, buf := newGCPRecordingLogger(t)
		wantErr := &pgconn.PgError{
			Code:      pgErrInsufficientPrivilege,
			Message:   "permission denied for table deleted_activities",
			TableName: "deleted_activities",
		}
		backend := &fakeBackend{
			rowsFn: func(_ context.Context, _, _ string, _ []any) (pgx.Rows, error) {
				return nil, wantErr
			},
		}
		repo := newActivityRepositoryWithBackend(backend)
		repo.logger = logger

		err := repo.queryTenantRows(context.Background(), "uid-secret-alpha", "test_rls", "SELECT 1", nil, func(_ rowScanner) error {
			return nil
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		assertTenantRLSErrorFlag(t, err, true)
		rec := assertSingleRLSErrorRecord(t, buf, "uid-secret-alpha", tenantRLSReasonPostgres42501, "test_rls")
		if rec["pg_code"] != "42501" || rec["table_name"] != "deleted_activities" {
			t.Errorf("unexpected 42501 metadata fields: %+v", rec)
		}
	})

	t.Run("does not emit RLS error log on ordinary non-42501 query errors", func(t *testing.T) {
		logger, buf := newGCPRecordingLogger(t)
		wantErr := errors.New("connection refused")
		backend := &fakeBackend{
			rowsFn: func(_ context.Context, _, _ string, _ []any) (pgx.Rows, error) {
				return nil, wantErr
			},
		}
		repo := newActivityRepositoryWithBackend(backend)
		repo.logger = logger

		err := repo.queryTenantRows(context.Background(), "uid-ordinary-err", "list", "SELECT 1", nil, func(_ rowScanner) error {
			return nil
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		assertTenantRLSErrorFlag(t, err, false)
		if buf.Len() != 0 {
			t.Errorf("expected no RLS error log for ordinary query error, got: %s", buf.String())
		}
	})

	t.Run("Ping propagates backend error", func(t *testing.T) {
		want := errors.New("connection refused")
		repo := newActivityRepositoryWithBackend(&fakeBackend{pingErr: want})
		if err := repo.Ping(context.Background()); !errors.Is(err, want) {
			t.Fatalf("Ping() = %v, want wrapped %v", err, want)
		}
	})
}

// TestAllRepositoryMethods_RouteThroughTenantSeam proves every read method on
// ActivityRepository routes through queryTenantRows with the exact caller
// userID and a non-empty SQL query.
func TestAllRepositoryMethods_RouteThroughTenantSeam(t *testing.T) {
	const uid = "uid-tenant-seam-check"

	cases := []struct {
		name string
		call func(r *ActivityRepository) error
	}{
		{
			name: "GetMultiSportMetrics",
			call: func(r *ActivityRepository) error {
				_, err := r.GetMultiSportMetrics(context.Background(), uid, 2024, []string{"Run"}, time.UTC)
				return err
			},
		},
		{
			name: "GetMultiSportMetricsByDateRange",
			call: func(r *ActivityRepository) error {
				_, err := r.GetMultiSportMetricsByDateRange(context.Background(), uid, "2024-01-01", "2024-12-31", []string{"Run"})
				return err
			},
		},
		{
			name: "GetMultiSportDailySummary",
			call: func(r *ActivityRepository) error {
				_, err := r.GetMultiSportDailySummary(context.Background(), uid, 2024, []string{"Run"}, time.UTC)
				return err
			},
		},
		{
			name: "GetMultiSportDailySummaryByDateRange",
			call: func(r *ActivityRepository) error {
				_, err := r.GetMultiSportDailySummaryByDateRange(context.Background(), uid, "2024-01-01", "2024-12-31", []string{"Run"})
				return err
			},
		},
		{
			name: "GetYearMetadata",
			call: func(r *ActivityRepository) error {
				_, err := r.GetYearMetadata(context.Background(), uid, 2024)
				return err
			},
		},
		{
			name: "GetActivityByID",
			call: func(r *ActivityRepository) error {
				_, err := r.GetActivityByID(context.Background(), uid, 42)
				return err
			},
		},
		{
			name: "ListActivities",
			call: func(r *ActivityRepository) error {
				_, err := r.ListActivities(context.Background(), repository.ActivityListFilter{UserID: uid, Limit: 10})
				return err
			},
		},
		{
			name: "AggregateActivities",
			call: func(r *ActivityRepository) error {
				_, err := r.AggregateActivities(context.Background(), repository.ActivityAggregateFilter{UserID: uid})
				return err
			},
		},
		{
			name: "GetMapTile",
			call: func(r *ActivityRepository) error {
				_, err := r.GetMapTile(context.Background(), uid, 10, 100, 100)
				return err
			},
		},
		{
			name: "GetMapRegionSummary",
			call: func(r *ActivityRepository) error {
				_, err := r.GetMapRegionSummary(context.Background(), uid)
				return err
			},
		},
		{
			name: "GetMapDataset",
			call: func(r *ActivityRepository) error {
				_, err := r.GetMapDataset(context.Background(), uid)
				return err
			},
		},
		{
			name: "CountUserActivities",
			call: func(r *ActivityRepository) error {
				_, err := r.CountUserActivities(context.Background(), uid)
				return err
			},
		},
		{
			name: "CheckTenantCanary",
			call: func(r *ActivityRepository) error {
				_, _, _, err := r.CheckTenantCanary(context.Background(), uid)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &fakeBackend{}
			repo := newActivityRepositoryWithBackend(backend)

			if err := tc.call(repo); err != nil {
				t.Fatalf("%s returned unexpected error: %v", tc.name, err)
			}
			if len(backend.calls) != 1 {
				t.Fatalf("%s made %d tenant backend calls, want 1", tc.name, len(backend.calls))
			}
			call := backend.calls[0]
			if call.userID != uid {
				t.Errorf("%s userID = %q, want %q", tc.name, call.userID, uid)
			}
			if strings.TrimSpace(call.sql) == "" {
				t.Errorf("%s sent empty SQL", tc.name)
			}
		})
	}
}

// brokenRows ends iteration at once with an error only rows.Err() reports.
type brokenRows struct {
	pgx.Rows
	err    error
	closed bool
}

func (r *brokenRows) Next() bool { return false }
func (r *brokenRows) Close()     { r.closed = true }
func (r *brokenRows) Err() error { return r.err }

func TestScanTenantRows(t *testing.T) {
	errStream := errors.New("connection reset mid-stream")
	errScan := errors.New("scan failed")
	ignoresRowsErr := func(rows pgx.Rows) error {
		for rows.Next() {
			t.Fatal("unexpected row")
		}
		return nil
	}

	for _, tc := range []struct {
		name string
		rows *brokenRows
		scan func(pgx.Rows) error
		want error
	}{
		{"surfaces a stream error the scan skipped", &brokenRows{err: errStream}, ignoresRowsErr, errStream},
		{"keeps the scan error", &brokenRows{err: errStream}, func(pgx.Rows) error { return errScan }, errScan},
		{"succeeds on a clean read", &brokenRows{}, ignoresRowsErr, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := scanTenantRows(tc.rows, tc.scan); !errors.Is(err, tc.want) {
				t.Errorf("scanTenantRows() = %v, want %v", err, tc.want)
			}
			if !tc.rows.closed {
				t.Error("rows were not closed")
			}
		})
	}
}
