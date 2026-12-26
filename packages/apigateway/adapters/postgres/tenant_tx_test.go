package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/repository"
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

func TestWithTenantTx_SuccessAndSavepoint(t *testing.T) {
	t.Run("rejects invalid tenant ID before opening transaction", func(t *testing.T) {
		backend := &fakeBackend{}
		repo := newActivityRepositoryWithBackend(backend)

		err := repo.withTenantTx(context.Background(), "", func(_ context.Context, _ DBQuerier) error {
			t.Fatal("fn must not run for invalid tenant ID")
			return nil
		})
		if !errors.Is(err, ErrInvalidTenantID) {
			t.Fatalf("err = %v, want ErrInvalidTenantID", err)
		}
		if len(backend.txs) != 0 {
			t.Errorf("opened %d transactions, want 0", len(backend.txs))
		}
	})

	t.Run("sets transaction-local GUC and commits on success", func(t *testing.T) {
		backend := &fakeBackend{}
		repo := newActivityRepositoryWithBackend(backend)

		err := repo.withTenantTx(context.Background(), "uid-alpha", func(_ context.Context, _ DBQuerier) error {
			return nil
		})
		if err != nil {
			t.Fatalf("withTenantTx: %v", err)
		}
		if len(backend.txs) != 1 {
			t.Fatalf("opened %d txs, want 1", len(backend.txs))
		}
		tx := backend.txs[0]
		if !tx.committed || tx.rolledBack {
			t.Errorf("committed=%v rolledBack=%v, want committed=true rolledBack=false", tx.committed, tx.rolledBack)
		}
		if len(tx.execSQLs) != 1 || tx.execSQLs[0] != setTenantConfigSQL {
			t.Fatalf("execSQLs = %v, want [%q]", tx.execSQLs, setTenantConfigSQL)
		}
		if len(tx.execArgs[0]) != 1 || tx.execArgs[0][0] != "uid-alpha" {
			t.Errorf("execArgs = %v, want [uid-alpha]", tx.execArgs[0])
		}
	})

	t.Run("savepoint mode rolls back read-only savepoint to clear SET LOCAL", func(t *testing.T) {
		backend := &fakeBackend{isSavepoint: true}
		repo := newActivityRepositoryWithBackend(backend)

		if err := repo.withTenantTx(context.Background(), "uid-alpha", func(_ context.Context, _ DBQuerier) error {
			return nil
		}); err != nil {
			t.Fatalf("withTenantTx: %v", err)
		}
		tx := backend.txs[0]
		if tx.committed || !tx.rolledBack {
			t.Errorf("savepoint committed=%v rolledBack=%v, want committed=false rolledBack=true", tx.committed, tx.rolledBack)
		}
	})
}

func TestWithTenantTx_ErrorPaths(t *testing.T) {
	t.Run("begin error propagates cleanly", func(t *testing.T) {
		want := errors.New("pool exhausted")
		repo := newActivityRepositoryWithBackend(&fakeBackend{beginErr: want})

		err := repo.withTenantTx(context.Background(), "uid-alpha", func(_ context.Context, _ DBQuerier) error {
			t.Fatal("fn must not run when begin fails")
			return nil
		})
		if !errors.Is(err, want) {
			t.Fatalf("err = %v, want wrapped %v", err, want)
		}
	})

	t.Run("set_config error rolls back and skips query", func(t *testing.T) {
		want := errors.New("set_config failed")
		backend := &fakeBackend{
			execFn: func(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
				return pgconn.CommandTag{}, want
			},
		}
		repo := newActivityRepositoryWithBackend(backend)

		err := repo.withTenantTx(context.Background(), "uid-alpha", func(_ context.Context, _ DBQuerier) error {
			t.Fatal("fn must not run when set_config fails")
			return nil
		})
		if !errors.Is(err, want) {
			t.Fatalf("err = %v, want wrapped %v", err, want)
		}
		tx := backend.txs[0]
		if !tx.rolledBack || tx.committed {
			t.Errorf("rolledBack=%v committed=%v, want rolledBack=true committed=false", tx.rolledBack, tx.committed)
		}
	})

	t.Run("query error rolls back including 42501 RLS error", func(t *testing.T) {
		want := &pgconn.PgError{Code: pgErrInsufficientPrivilege, Message: "permission denied"}
		backend := &fakeBackend{}
		repo := newActivityRepositoryWithBackend(backend)

		err := repo.withTenantTx(context.Background(), "uid-alpha", func(_ context.Context, _ DBQuerier) error {
			return want
		})
		if !errors.Is(err, want) {
			t.Fatalf("err = %v, want %v", err, want)
		}
		tx := backend.txs[0]
		if !tx.rolledBack || tx.committed {
			t.Errorf("rolledBack=%v committed=%v, want rolledBack=true committed=false", tx.rolledBack, tx.committed)
		}
	})

	t.Run("commit error triggers rollback cleanup", func(t *testing.T) {
		want := errors.New("commit failed")
		backend := &fakeBackend{commitErr: want}
		repo := newActivityRepositoryWithBackend(backend)

		err := repo.withTenantTx(context.Background(), "uid-alpha", func(_ context.Context, _ DBQuerier) error {
			return nil
		})
		if !errors.Is(err, want) {
			t.Fatalf("err = %v, want wrapped %v", err, want)
		}
		tx := backend.txs[0]
		if !tx.rolledBack || tx.committed {
			t.Errorf("rolledBack=%v committed=%v, want rolledBack=true committed=false", tx.rolledBack, tx.committed)
		}
	})
}

func TestWithTenantTx_CancelAndPanicCleanup(t *testing.T) {
	t.Run("canceled context rolls back using non-canceled cleanup context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		backend := &fakeBackend{}
		repo := newActivityRepositoryWithBackend(backend)

		err := repo.withTenantTx(ctx, "uid-alpha", func(_ context.Context, _ DBQuerier) error {
			cancel()
			return ctx.Err()
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		tx := backend.txs[0]
		if !tx.rolledBack {
			t.Fatal("expected rollback on canceled context")
		}
		if tx.rollbackCtxErr != nil {
			t.Errorf("rollback context must be live (not already canceled), got err=%v", tx.rollbackCtxErr)
		}
	})

	t.Run("panic inside fn rolls back before re-panicking", func(t *testing.T) {
		backend := &fakeBackend{}
		repo := newActivityRepositoryWithBackend(backend)

		var recovered any
		func() {
			defer func() { recovered = recover() }()
			if err := repo.withTenantTx(context.Background(), "uid-alpha", func(_ context.Context, _ DBQuerier) error {
				//nolint:forbidigo // intentional panic to verify deferred rollback during stack unwinding
				panic("unexpected bug")
			}); err != nil {
				t.Errorf("unexpected error before panic: %v", err)
			}
		}()
		if recovered != "unexpected bug" {
			t.Fatalf("recovered = %v, want %q", recovered, "unexpected bug")
		}
		if len(backend.txs) != 1 || !backend.txs[0].rolledBack || backend.txs[0].committed {
			t.Errorf("expected single rolled-back tx after panic, got %+v", backend.txs)
		}
	})
}

// TestAllRepositoryMethods_SetTenantContext proves every read method on
// ActivityRepository routes through withTenantTx and sets app.current_user_id
// locally with the exact caller-supplied userID.
func TestAllRepositoryMethods_SetTenantContext(t *testing.T) {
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
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &fakeBackend{
				queryRowFn: func(_ context.Context, _ string, _ ...any) pgx.Row {
					return &fakeRow{scanFn: func(dest ...any) error {
						// GetActivityByID treats ErrNoRows as clean not-found;
						// single-value scans (tile/count) succeed with zero value.
						if len(dest) > 1 {
							return pgx.ErrNoRows
						}
						return nil
					}}
				},
			}
			repo := newActivityRepositoryWithBackend(backend)

			if err := tc.call(repo); err != nil {
				t.Fatalf("%s returned unexpected error: %v", tc.name, err)
			}
			if len(backend.txs) != 1 {
				t.Fatalf("%s opened %d transactions, want 1", tc.name, len(backend.txs))
			}
			tx := backend.txs[0]
			if !tx.committed {
				t.Errorf("%s did not commit its tenant transaction", tc.name)
			}
			if len(tx.execSQLs) != 1 || tx.execSQLs[0] != setTenantConfigSQL {
				t.Errorf("%s execSQLs = %v, want [%q]", tc.name, tx.execSQLs, setTenantConfigSQL)
			}
			if len(tx.execArgs) != 1 || len(tx.execArgs[0]) != 1 || tx.execArgs[0][0] != uid {
				t.Errorf("%s set_config args = %v, want [%q]", tc.name, tx.execArgs, uid)
			}
		})
	}
}
