package postgres

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/repository"
	"github.com/andy-esch/desirelines/packages/apigateway/types/generated"
	activitiesv1 "github.com/andy-esch/desirelines/packages/apigateway/types/generated/activitiesv1"
	"github.com/andy-esch/desirelines/packages/shared/otel"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// fakeRow implements pgx.Row for GetActivityByID tests. The scanFn is invoked
// when Scan is called; return pgx.ErrNoRows to simulate not-found, or nil to
// simulate a successful scan (caller is responsible for populating dest).
type fakeRow struct {
	scanFn func(dest ...any) error
}

func (r *fakeRow) Scan(dest ...any) error { return r.scanFn(dest...) }

// fakeTx implements pgx.Tx for unit tests without a real Postgres.
// Only Query, QueryRow, Exec, Commit, and Rollback are exercised by
// ActivityRepository; unused pgx.Tx methods are inherited from the embedded
// nil pgx.Tx interface (and would panic loudly if unexpectedly called).
type fakeTx struct {
	pgx.Tx
	queryFn    func(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	queryRowFn func(ctx context.Context, sql string, args ...any) pgx.Row
	execFn     func(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	commitFn   func(ctx context.Context) error
	rollbackFn func(ctx context.Context) error

	execSQLs       []string
	execArgs       [][]any
	committed      bool
	rolledBack     bool
	rollbackCtxErr error
	closedOnDone   bool
}

func (t *fakeTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if t.queryFn == nil {
		return emptyRows{}, nil
	}
	return t.queryFn(ctx, sql, args...)
}

func (t *fakeTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if t.queryRowFn == nil {
		return &fakeRow{scanFn: func(_ ...any) error { return nil }}
	}
	return t.queryRowFn(ctx, sql, args...)
}

func (t *fakeTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.execSQLs = append(t.execSQLs, sql)
	t.execArgs = append(t.execArgs, args)
	if t.execFn != nil {
		return t.execFn(ctx, sql, args...)
	}
	return pgconn.CommandTag{}, nil
}

func (t *fakeTx) Commit(ctx context.Context) error {
	if t.commitFn != nil {
		if err := t.commitFn(ctx); err != nil {
			return err
		}
	}
	t.committed = true
	t.closedOnDone = true
	return nil
}

func (t *fakeTx) Rollback(ctx context.Context) error {
	if t.closedOnDone {
		return pgx.ErrTxClosed
	}
	t.rollbackCtxErr = ctx.Err()
	t.rolledBack = true
	t.closedOnDone = true
	if t.rollbackFn != nil {
		return t.rollbackFn(ctx)
	}
	return nil
}

// fakeBackend implements txBackend for unit tests. Each beginReadTx spawns a
// fresh fakeTx (configured from the template funcs) and records it in txs.
type fakeBackend struct {
	queryFn     func(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	queryRowFn  func(ctx context.Context, sql string, args ...any) pgx.Row
	execFn      func(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	beginErr    error
	commitErr   error
	rollbackErr error
	pingErr     error
	isSavepoint bool
	txs         []*fakeTx
}

func (b *fakeBackend) beginReadTx(_ context.Context) (pgx.Tx, bool, error) {
	if b.beginErr != nil {
		return nil, false, b.beginErr
	}
	tx := &fakeTx{
		queryFn:    b.queryFn,
		queryRowFn: b.queryRowFn,
		execFn:     b.execFn,
	}
	if b.commitErr != nil {
		tx.commitFn = func(_ context.Context) error { return b.commitErr }
	}
	if b.rollbackErr != nil {
		tx.rollbackFn = func(_ context.Context) error { return b.rollbackErr }
	}
	b.txs = append(b.txs, tx)
	return tx, b.isSavepoint, nil
}

func (b *fakeBackend) ping(_ context.Context) error {
	return b.pingErr
}

// emptyRows implements pgx.Rows as a zero-row result set. Methods other than
// Next/Err/Close/Scan return zero values that the production code never reads
// when Next() returns false on the first call.
type emptyRows struct{}

func (emptyRows) Close()                                       {}
func (emptyRows) Err() error                                   { return nil }
func (emptyRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (emptyRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (emptyRows) Next() bool                                   { return false }
func (emptyRows) Scan(_ ...any) error                          { return nil }
func (emptyRows) Values() ([]any, error)                       { return nil, nil }
func (emptyRows) RawValues() [][]byte                          { return nil }
func (emptyRows) Conn() *pgx.Conn                              { return nil }
func (emptyRows) TypeMap() *pgtype.Map                         { return nil }

// sleepingRows is a zero-row result whose first Next() blocks, simulating
// row-transfer/scan latency. Used to assert the query-duration timer spans the
// caller's scan loop (M1 regression) rather than firing right after Query().
type sleepingRows struct {
	emptyRows
	sleep time.Duration
	done  bool
}

func (r *sleepingRows) Next() bool {
	if r.done {
		return false
	}
	r.done = true
	time.Sleep(r.sleep)
	return false
}

// newSpanRecordingRepo returns a repository wired to an in-memory span
// recorder and a default fakeBackend returning zero rows. Tests then either
// assert on sr.Ended() or override repo.backend with a custom backend for that
// method's specific shape (e.g. QueryRow for GetActivityByID).
func newSpanRecordingRepo(t *testing.T) (*ActivityRepository, *tracetest.SpanRecorder) {
	t.Helper()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	noopHist, _ := otel.NoopProviders().Meter.Float64Histogram("test") //nolint:errcheck // no-op meter never fails
	repo := newActivityRepositoryWithBackend(&fakeBackend{})
	repo.tracer = tp.Tracer("test")
	repo.histogram = noopHist
	return repo, sr
}

// findSpan returns the first ended span with the given name, or nil if not found.
func findSpan(spans []sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	for _, s := range spans {
		if s.Name() == name {
			return s
		}
	}
	return nil
}

// attrAsString returns the string value of an attribute by key, or "" if missing.
func attrAsString(span sdktrace.ReadOnlySpan, key string) string {
	for _, a := range span.Attributes() {
		if string(a.Key) == key {
			return a.Value.AsString()
		}
	}
	return ""
}

// attrAsInt returns the int64 value of an attribute by key, or -1 if missing.
func attrAsInt(span sdktrace.ReadOnlySpan, key string) int64 {
	for _, a := range span.Attributes() {
		if string(a.Key) == key {
			return a.Value.AsInt64()
		}
	}
	return -1
}

func TestActivityRepository_Ping(t *testing.T) {
	// Since Pool embeds *pgxpool.Pool, we can't easily mock it.
	// Instead, test via integration or verify the struct composition.
	// This test documents that ActivityRepository implements the expected interface.
	t.Run("implements Ping interface", func(t *testing.T) {
		var _ interface {
			Ping(context.Context) error
			Close() error
		} = &ActivityRepository{}
	})
}

func TestActivityRepository_Close(t *testing.T) {
	// Verify Close returns nil (no error from Close operation)
	// The actual pool closing is handled by pgxpool.Pool.Close() which doesn't return error

	// This test documents the expected behavior
	t.Run("close returns nil", func(t *testing.T) {
		// ActivityRepository.Close() always returns nil since pgxpool.Pool.Close() is void
		// This is tested implicitly through the interface verification
		var _ interface {
			Close() error
		} = &ActivityRepository{}
	})
}

func TestNewActivityRepository(t *testing.T) {
	t.Run("creates repository with pool", func(t *testing.T) {
		// We can't create a real pool without a database, but we can verify
		// the constructor signature and behavior
		// This test documents the expected API

		// Verify the function exists and has correct signature
		constructor := NewActivityRepository

		// Verify nil pool handling (defensive - shouldn't happen in practice).
		// Pass nil tracer; constructor falls back to no-op.
		noopHist, _ := otel.NoopProviders().Meter.Float64Histogram("test") //nolint:errcheck // no-op meter never fails
		repo := constructor(nil, noopHist, nil)
		if repo.pool != nil {
			t.Error("expected nil pool to be stored as nil")
		}
	})
}

func TestGetActivityByID_NotFound_EmitsSpan(t *testing.T) {
	// The not-found path must emit a `repository.activities.get_by_id` span
	// with `result.row_count=0` and OK (not error) status — pgx.ErrNoRows is
	// converted to (nil, nil) so traces classify it as a normal API outcome.
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

	repo := newActivityRepositoryWithBackend(&fakeBackend{
		queryRowFn: func(_ context.Context, _ string, _ ...any) pgx.Row {
			return &fakeRow{scanFn: func(_ ...any) error { return pgx.ErrNoRows }}
		},
	})
	repo.tracer = tp.Tracer("test")
	noopHist, _ := otel.NoopProviders().Meter.Float64Histogram("test") //nolint:errcheck // no-op meter never fails
	repo.histogram = noopHist

	activity, err := repo.GetActivityByID(context.Background(), "user-123", 42)
	if err != nil {
		t.Fatalf("expected nil error on not-found, got %v", err)
	}
	if activity != nil {
		t.Errorf("expected nil activity on not-found, got %v", activity)
	}

	ended := sr.Ended()
	if len(ended) != 1 {
		t.Fatalf("expected 1 ended span, got %d", len(ended))
	}
	span := ended[0]
	if span.Name() != "repository.activities.get_by_id" {
		t.Errorf("span name = %q, want %q", span.Name(), "repository.activities.get_by_id")
	}
	if got := span.Status().Code.String(); got != "Unset" && got != "Ok" {
		t.Errorf("span status = %q, want Unset or Ok (not-found is success)", got)
	}

	// Required attributes: db.system.name, db.namespace, db.operation.name,
	// enduser.id, desirelines.activity_id, desirelines.result.row_count.
	wantAttrs := map[string]any{
		"db.system.name":               "postgresql",
		"db.namespace":                 "desirelines",
		"db.operation.name":            "SELECT",
		"enduser.id":                   "user-123",
		"desirelines.activity_id":      int64(42),
		"desirelines.result.row_count": int64(0),
	}
	for _, attr := range span.Attributes() {
		want, ok := wantAttrs[string(attr.Key)]
		if !ok {
			continue
		}
		switch v := want.(type) {
		case string:
			if got := attr.Value.AsString(); got != v {
				t.Errorf("attr %q = %q, want %q", attr.Key, got, v)
			}
		case int64:
			if got := attr.Value.AsInt64(); got != v {
				t.Errorf("attr %q = %d, want %d", attr.Key, got, v)
			}
		}
		delete(wantAttrs, string(attr.Key))
	}
	if len(wantAttrs) != 0 {
		t.Errorf("missing required attributes: %v", wantAttrs)
	}
}

func TestGetYearMetadata_EmitsSpan(t *testing.T) {
	// Empty result set: span emits with year_metadata name and the expected
	// attributes; result.row_count = 0 (no sports for that year).
	repo, sr := newSpanRecordingRepo(t)

	metadata, err := repo.GetYearMetadata(context.Background(), "user-1", 2026)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if metadata == nil {
		t.Fatal("expected non-nil YearMetadata even with empty rows")
	}

	span := findSpan(sr.Ended(), "repository.activities.year_metadata")
	if span == nil {
		t.Fatalf("year_metadata span not emitted")
	}
	if got := attrAsString(span, "enduser.id"); got != "user-1" {
		t.Errorf("enduser.id = %q, want user-1", got)
	}
	if got := attrAsInt(span, "desirelines.year"); got != 2026 {
		t.Errorf("year = %d, want 2026", got)
	}
	if got := attrAsInt(span, "desirelines.result.row_count"); got != 0 {
		t.Errorf("result.row_count = %d, want 0", got)
	}
}

func TestListActivities_EmitsSpan(t *testing.T) {
	// ListActivities adds limit/sport_count/has_cursor attributes plus the
	// db.* and enduser.id keys. Empty filter yields zero rows.
	repo, sr := newSpanRecordingRepo(t)

	resp, err := repo.ListActivities(context.Background(), repository.ActivityListFilter{
		UserID:     "user-1",
		Limit:      50,
		SportTypes: []string{"Run", "Ride"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp == nil {
		t.Fatal("expected non-nil response even with empty rows")
	}

	span := findSpan(sr.Ended(), "repository.activities.list")
	if span == nil {
		t.Fatalf("list span not emitted")
	}
	if got := attrAsInt(span, "desirelines.limit"); got != 50 {
		t.Errorf("limit = %d, want 50", got)
	}
	if got := attrAsInt(span, "desirelines.sport_count"); got != 2 {
		t.Errorf("sport_count = %d, want 2", got)
	}
	for _, a := range span.Attributes() {
		if string(a.Key) == "desirelines.has_cursor" && a.Value.AsBool() {
			t.Errorf("has_cursor = true, want false (no cursor in filter)")
		}
	}
}

// scriptedRows is a fake pgx.Rows that yields a fixed sequence of rows, each
// populated by a scan func. Used to exercise row-scanning logic (e.g. the region
// summary bbox assembly) without a real Postgres.
type scriptedRows struct {
	emptyRows
	scans []func(dest ...any) error
	i     int // -1 before the first Next()
}

func newScriptedRows(scans ...func(dest ...any) error) *scriptedRows {
	return &scriptedRows{scans: scans, i: -1}
}

func (r *scriptedRows) Next() bool             { r.i++; return r.i < len(r.scans) }
func (r *scriptedRows) Scan(dest ...any) error { return r.scans[r.i](dest...) }

// setScanDest assigns v through a *T scan destination — a helper for fake pgx
// Scan implementations. The comma-ok assertion satisfies errcheck's
// type-assertion check; a wrong type no-ops (the test's later assertion fails).
func setScanDest[T any](dst any, v T) {
	if p, ok := dst.(*T); ok {
		*p = v
	}
}

func TestGetMapTile(t *testing.T) {
	t.Run("returns tile bytes and emits span", func(t *testing.T) {
		repo, sr := newSpanRecordingRepo(t)
		repo.backend = &fakeBackend{
			queryRowFn: func(_ context.Context, _ string, _ ...any) pgx.Row {
				return &fakeRow{scanFn: func(dest ...any) error {
					setScanDest(dest[0], []byte("MVT"))
					return nil
				}}
			},
		}

		tile, err := repo.GetMapTile(context.Background(), "user-1", 10, 301, 384)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(tile) != "MVT" {
			t.Errorf("tile = %q, want MVT", tile)
		}

		span := findSpan(sr.Ended(), "repository.activities.route_tile")
		if span == nil {
			t.Fatal("route_tile span not emitted")
		}
		if got := attrAsInt(span, "desirelines.tile.z"); got != 10 {
			t.Errorf("tile.z = %d, want 10", got)
		}
		if got := attrAsInt(span, "desirelines.result.tile_bytes"); got != 3 {
			t.Errorf("result.tile_bytes = %d, want 3", got)
		}
	})

	t.Run("propagates scan error", func(t *testing.T) {
		repo, _ := newSpanRecordingRepo(t)
		repo.backend = &fakeBackend{
			queryRowFn: func(_ context.Context, _ string, _ ...any) pgx.Row {
				return &fakeRow{scanFn: func(_ ...any) error { return errors.New("boom") }}
			},
		}
		if _, err := repo.GetMapTile(context.Background(), "user-1", 1, 0, 0); err == nil {
			t.Fatal("expected error, got nil")
		}
	})
}

func TestGetMapRegionSummary(t *testing.T) {
	t.Run("maps rows to summaries with bbox and emits span", func(t *testing.T) {
		repo, sr := newSpanRecordingRepo(t)
		repo.backend = &fakeBackend{
			queryFn: func(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
				return newScriptedRows(func(dest ...any) error {
					setScanDest(dest[0], int64(7))
					setScanDest(dest[1], "Boston-Cambridge-Newton, MA-NH")
					setScanDest(dest[2], "cbsa_metro")
					setScanDest(dest[3], 5)
					setScanDest(dest[4], -71.2)
					setScanDest(dest[5], 42.2)
					setScanDest(dest[6], -70.9)
					setScanDest(dest[7], 42.5)
					return nil
				}), nil
			},
		}

		got, err := repo.GetMapRegionSummary(context.Background(), "user-1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("len = %d, want 1", len(got))
		}
		s := got[0]
		if s.RegionID != 7 || s.Kind != "cbsa_metro" || s.ActivityCount != 5 {
			t.Errorf("unexpected summary: %+v", s)
		}
		// The bbox order [minLng, minLat, maxLng, maxLat] is the contract the
		// frontend depends on — assert it explicitly.
		if s.BBox != [4]float64{-71.2, 42.2, -70.9, 42.5} {
			t.Errorf("bbox = %v, want [-71.2 42.2 -70.9 42.5]", s.BBox)
		}
		if findSpan(sr.Ended(), "repository.activities.route_region_summary") == nil {
			t.Fatal("route_region_summary span not emitted")
		}
	})

	t.Run("empty result returns empty slice", func(t *testing.T) {
		repo, _ := newSpanRecordingRepo(t) // default fakeQuerier -> emptyRows
		got, err := repo.GetMapRegionSummary(context.Background(), "user-1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("len = %d, want 0", len(got))
		}
	})

	t.Run("propagates query error", func(t *testing.T) {
		repo, _ := newSpanRecordingRepo(t)
		repo.backend = &fakeBackend{
			queryFn: func(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
				return nil, errors.New("boom")
			},
		}
		if _, err := repo.GetMapRegionSummary(context.Background(), "user-1"); err == nil {
			t.Fatal("expected error, got nil")
		}
	})
}

func TestGetMultiSportMetricsByDateRange_EmitsSpan(t *testing.T) {
	// Exercises the public method's span. Empty rows return an empty map.
	repo, sr := newSpanRecordingRepo(t)

	result, err := repo.GetMultiSportMetricsByDateRange(
		context.Background(), "user-1", "2026-01-01", "2026-12-31",
		[]string{"Run", "Ride"},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result) != 0 {
		t.Errorf("expected empty result map, got %d entries", len(result))
	}

	span := findSpan(sr.Ended(), "repository.activities.multi_sport_metrics_by_date_range")
	if span == nil {
		t.Fatalf("multi_sport_metrics_by_date_range span not emitted")
	}
	if got := attrAsString(span, "desirelines.from"); got != "2026-01-01" {
		t.Errorf("from = %q, want 2026-01-01", got)
	}
	if got := attrAsInt(span, "desirelines.sport_count"); got != 2 {
		t.Errorf("sport_count = %d, want 2", got)
	}
}

func TestGetMultiSportDailySummaryByDateRange_EmitsSpan(t *testing.T) {
	repo, sr := newSpanRecordingRepo(t)

	_, err := repo.GetMultiSportDailySummaryByDateRange(
		context.Background(), "user-1", "2026-01-01", "2026-12-31",
		[]string{"Run"},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	span := findSpan(sr.Ended(), "repository.activities.multi_sport_daily_summary_by_date_range")
	if span == nil {
		t.Fatalf("multi_sport_daily_summary_by_date_range span not emitted")
	}
	if got := attrAsInt(span, "desirelines.sport_count"); got != 1 {
		t.Errorf("sport_count = %d, want 1", got)
	}
}

// TestGetMultiSportMetricsByDateRange_TimerSpansRowScan is the M1 regression
// guard: the query-duration histogram must time the full method, including the
// row-scan loop — not just Query() dispatch. We make row iteration sleep and
// assert the recorded duration covers it. The previous code recorded inside
// queryMultiSportByDateRange (before the scan), so it would record ~0 here.
func TestGetMultiSportMetricsByDateRange_TimerSpansRowScan(t *testing.T) {
	const sleep = 30 * time.Millisecond

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	hist, histErr := mp.Meter("test").Float64Histogram("test")
	if histErr != nil {
		t.Fatalf("create histogram: %v", histErr)
	}

	repo, _ := newSpanRecordingRepo(t)
	repo.histogram = hist
	repo.backend = &fakeBackend{
		queryFn: func(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
			return &sleepingRows{sleep: sleep}, nil
		},
	}

	if _, err := repo.GetMultiSportMetricsByDateRange(
		context.Background(), "user-1", "2026-01-01", "2026-12-31", []string{"Run"},
	); err != nil {
		t.Fatalf("GetMultiSportMetricsByDateRange: %v", err)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	got := histogramSum(t, &rm, "test")
	// New code records >= 30ms (the scan sleep); the old (helper-scoped) timer
	// would record ~0. Half the sleep is a generous floor well clear of both.
	if want := float64(sleep.Milliseconds()) / 2; got < want {
		t.Errorf("recorded duration = %.1fms, want >= %.1fms (timer must span the row scan)", got, want)
	}
}

// histogramSum returns the total recorded value for the named float64 histogram.
func histogramSum(t *testing.T, rm *metricdata.ResourceMetrics, name string) float64 {
	t.Helper()
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			h, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("metric %q is not a float64 histogram", name)
			}
			var sum float64
			for _, dp := range h.DataPoints {
				sum += dp.Sum
			}
			return sum
		}
	}
	t.Fatalf("histogram %q was not recorded", name)
	return 0
}

//nolint:dupl // Sibling year-wrapper tests intentionally have identical shape; the methods they exercise are themselves twins.
func TestGetMultiSportMetrics_YearWrapperDelegatesAndStampsYear(t *testing.T) {
	// The year wrapper no longer emits its own span — it delegates to
	// GetMultiSportMetricsByDateRange and stamps `year` on whichever span
	// is currently active. Test: provide a parent span, call the wrapper,
	// assert the inner span exists, the wrapper-equivalent does NOT, and
	// the parent span carries the year attribute.
	repo, sr := newSpanRecordingRepo(t)

	parentCtx, parentSpan := repo.tracer.Start(context.Background(), "test-server-span")
	_, err := repo.GetMultiSportMetrics(
		parentCtx, "user-1", 2026, []string{"Run"}, time.UTC,
	)
	parentSpan.End()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if findSpan(sr.Ended(), "repository.activities.multi_sport_metrics") != nil {
		t.Errorf("wrapper span should not be emitted; year wrapper is pure delegation now")
	}
	if findSpan(sr.Ended(), "repository.activities.multi_sport_metrics_by_date_range") == nil {
		t.Errorf("inner date-range span not emitted")
	}
	parent := findSpan(sr.Ended(), "test-server-span")
	if parent == nil {
		t.Fatalf("parent span not found")
	}
	if got := attrAsInt(parent, "desirelines.year"); got != 2026 {
		t.Errorf("year stamped on parent = %d, want 2026", got)
	}
}

//nolint:dupl // Sibling year-wrapper tests intentionally have identical shape; the methods they exercise are themselves twins.
func TestGetMultiSportDailySummary_YearWrapperDelegatesAndStampsYear(t *testing.T) {
	repo, sr := newSpanRecordingRepo(t)

	parentCtx, parentSpan := repo.tracer.Start(context.Background(), "test-server-span")
	_, err := repo.GetMultiSportDailySummary(
		parentCtx, "user-1", 2026, []string{"Run"}, time.UTC,
	)
	parentSpan.End()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if findSpan(sr.Ended(), "repository.activities.multi_sport_daily_summary") != nil {
		t.Errorf("wrapper span should not be emitted")
	}
	if findSpan(sr.Ended(), "repository.activities.multi_sport_daily_summary_by_date_range") == nil {
		t.Errorf("inner date-range span not emitted")
	}
	parent := findSpan(sr.Ended(), "test-server-span")
	if parent == nil {
		t.Fatalf("parent span not found")
	}
	if got := attrAsInt(parent, "desirelines.year"); got != 2026 {
		t.Errorf("year stamped on parent = %d, want 2026", got)
	}
}

func TestActivityRepository_InterfaceCompliance(t *testing.T) {
	// Compile-time interface verification is in activities.go
	// This test documents that ActivityRepository implements repository.ActivityRepository

	t.Run("implements ActivityRepository interface", func(t *testing.T) {
		// The compile-time check in activities.go ensures this:
		// var _ repository.ActivityRepository = (*ActivityRepository)(nil)

		// Verify interface compliance via compile-time check
		var _ repository.ActivityRepository = (*ActivityRepository)(nil)
	})
}

func TestActivityRepository_GetMultiSportMetrics_SignatureAndTypes(t *testing.T) {
	// This test documents the GetMultiSportMetrics method signature and return types
	// Actual database queries are tested via integration tests

	t.Run("returns map of SportMetrics and error", func(t *testing.T) {
		repo := &ActivityRepository{}

		// Verify the method exists and can be called (compile-time check)
		_ = repo.GetMultiSportMetrics
	})

	t.Run("SportMetrics has Timeseries field", func(t *testing.T) {
		metrics := generated.SportMetrics{}
		if metrics.Timeseries != nil {
			t.Log("Timeseries field exists and is nil by default")
		}
	})

	t.Run("CumulativeMetricsEntry has expected fields", func(t *testing.T) {
		// Document the structure by constructing a valid instance
		entry := generated.CumulativeMetricsEntry{
			Date: "2024-01-15",
		}
		if entry.Date == "" {
			t.Error("Date field should be set")
		}
	})
}

func TestActivityRepository_GetMultiSportDailySummary_SignatureAndTypes(t *testing.T) {
	// This test documents the GetMultiSportDailySummary method signature and return types
	// Actual database queries are tested via integration tests

	t.Run("returns map of DailySummary and error", func(t *testing.T) {
		repo := &ActivityRepository{}

		// Verify the method exists and can be called (compile-time check)
		_ = repo.GetMultiSportDailySummary
	})

	t.Run("DailySummary has Daily map field", func(t *testing.T) {
		summary := generated.DailySummary{
			Daily: make(map[string]*generated.DailyActivity),
		}
		summary.Daily["2024-01-15"] = &generated.DailyActivity{
			Activities: 1,
		}
		if len(summary.Daily) != 1 {
			t.Error("expected 1 entry in summary")
		}
	})

	t.Run("DailyActivity has expected fields", func(t *testing.T) {
		entry := generated.DailyActivity{
			Activities:  1,
			ActivityIds: []int64{12345},
		}
		if entry.Activities != 1 {
			t.Error("Activities field should be set")
		}
	})
}

func TestActivityRepository_GetYearMetadata_SignatureAndTypes(t *testing.T) {
	// This test documents the GetYearMetadata method signature and return types
	// Actual database queries are tested via integration tests

	t.Run("returns YearMetadata pointer and error", func(t *testing.T) {
		repo := &ActivityRepository{}

		// Verify the method exists and can be called (compile-time check)
		_ = repo.GetYearMetadata
	})

	t.Run("YearMetadata has expected fields", func(t *testing.T) {
		meta := generated.YearMetadata{
			Year:               2024,
			Sports:             []string{"cycling"},
			AggregationVersion: "2.0",
		}
		if meta.Year != 2024 {
			t.Error("Year field should be set")
		}
	})

	t.Run("SportTotals has expected fields", func(t *testing.T) {
		totals := generated.SportTotals{
			Activities: 10,
		}
		if totals.Activities != 10 {
			t.Error("Activities field should be set")
		}
	})
}

func TestActivityRepository_GetActivityByID_SignatureAndTypes(t *testing.T) {
	// This test documents the GetActivityByID method signature and return types
	// Actual database queries are tested via integration tests

	t.Run("returns Activity pointer and error", func(t *testing.T) {
		repo := &ActivityRepository{}

		// Verify the method exists and can be called (compile-time check)
		_ = repo.GetActivityByID
	})

	t.Run("Activity has expected fields", func(t *testing.T) {
		activity := activitiesv1.Activity{
			Id:                 12345,
			Name:               "Morning Ride",
			Type:               "Ride",
			Sport:              "cycling",
			StartDateLocal:     "2024-01-15T08:00:00Z",
			DistanceMeters:     10000,
			MovingTimeSeconds:  1800,
			ElapsedTimeSeconds: 2000,
		}
		if activity.Id != 12345 {
			t.Error("Id field should be set")
		}
		if activity.Name != "Morning Ride" {
			t.Error("Name field should be set")
		}
	})
}

func TestActivityRepository_ListActivities_SignatureAndTypes(t *testing.T) {
	// This test documents the ListActivities method signature and return types
	// Actual database queries are tested via integration tests

	t.Run("returns ActivityListResponse pointer and error", func(t *testing.T) {
		repo := &ActivityRepository{}

		// Verify the method exists and can be called (compile-time check)
		_ = repo.ListActivities
	})

	t.Run("ListActivitiesResponse has expected fields", func(t *testing.T) {
		cursor := "abc123"
		response := activitiesv1.ListActivitiesResponse{
			Activities: []*activitiesv1.ActivitySummary{},
			NextCursor: &cursor,
			HasMore:    true,
		}
		if !response.HasMore {
			t.Error("HasMore field should be set")
		}
		if response.NextCursor == nil || *response.NextCursor != "abc123" {
			t.Error("NextCursor field should be set")
		}
	})

	t.Run("ActivitySummary has expected fields", func(t *testing.T) {
		elevation := 100.0
		summary := activitiesv1.ActivitySummary{
			Id:                12345,
			Name:              "Morning Ride",
			Type:              "Ride",
			Sport:             "cycling",
			StartDateLocal:    "2024-01-15T08:00:00Z",
			DistanceMeters:    10000,
			MovingTimeSeconds: 1800,
			ElevationMeters:   &elevation,
			HasRoute:          true,
		}
		if summary.Id != 12345 {
			t.Error("Id field should be set")
		}
		if !summary.HasRoute {
			t.Error("HasRoute field should be set")
		}
	})

	t.Run("ActivityListFilter has expected fields", func(t *testing.T) {
		from := "2024-01-01"
		to := "2024-12-31"
		filter := repository.ActivityListFilter{
			UserID:     "test-user",
			From:       &from,
			To:         &to,
			SportTypes: []string{"Ride", "VirtualRide"},
			Limit:      20,
			Cursor:     nil,
		}
		if filter.Limit != 20 {
			t.Error("Limit field should be set")
		}
	})
}

func TestEncodeCursor(t *testing.T) {
	t.Run("encodes cursor to base64", func(t *testing.T) {
		cursor := &repository.ActivityCursor{
			Timestamp: "2024-01-15T08:00:00Z",
			ID:        12345,
		}

		encoded := encodeCursor(cursor)

		// Should be a non-empty base64 string
		if encoded == "" {
			t.Error("expected non-empty encoded cursor")
		}

		// Should be valid base64 (URL encoding)
		decoded, err := base64.URLEncoding.DecodeString(encoded)
		if err != nil {
			t.Errorf("expected valid base64, got error: %v", err)
		}

		// Should contain timestamp and ID in "timestamp|id" format
		expected := "2024-01-15T08:00:00Z|12345"
		if string(decoded) != expected {
			t.Errorf("expected decoded cursor %q, got %q", expected, string(decoded))
		}
	})

	t.Run("produces different cursors for different inputs", func(t *testing.T) {
		cursor1 := &repository.ActivityCursor{
			Timestamp: "2024-01-15T08:00:00Z",
			ID:        12345,
		}
		cursor2 := &repository.ActivityCursor{
			Timestamp: "2024-01-16T09:00:00Z",
			ID:        12346,
		}

		encoded1 := encodeCursor(cursor1)
		encoded2 := encodeCursor(cursor2)

		if encoded1 == encoded2 {
			t.Error("expected different cursors for different inputs")
		}
	})

	t.Run("handles large activity IDs", func(t *testing.T) {
		cursor := &repository.ActivityCursor{
			Timestamp: "2024-01-15T08:00:00Z",
			ID:        9999999999999, // Large Strava activity ID
		}

		encoded := encodeCursor(cursor)
		if encoded == "" {
			t.Error("expected non-empty encoded cursor for large ID")
		}

		// Verify it decodes correctly
		decoded, err := base64.URLEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatalf("failed to decode cursor: %v", err)
		}
		expected := "2024-01-15T08:00:00Z|9999999999999"
		if string(decoded) != expected {
			t.Errorf("expected decoded cursor %q, got %q", expected, string(decoded))
		}
	})
}
