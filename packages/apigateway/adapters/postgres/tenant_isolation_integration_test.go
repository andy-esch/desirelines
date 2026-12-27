//go:build integration

package postgres_test

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/adapters/postgres"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/mvt"
	"github.com/andy-esch/desirelines/packages/apigateway/repository"
	"github.com/andy-esch/desirelines/packages/apigateway/types/generated"
	activitiesv1 "github.com/andy-esch/desirelines/packages/apigateway/types/generated/activitiesv1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	tenantUserA     = "900000101"                 // legacy numeric UID
	tenantUserB     = "uid-indep-nonnumeric-b9f2" // independent nonnumeric opaque UID
	tenantUserEmpty = "uid-indep-empty-c000"      // authenticated UID with zero rows
)

type tenantFixtures struct {
	sharedRegion int64
	onlyARegion  int64
	onlyBRegion  int64
	aSharedRun   int64
	aOnlyRide    int64
	aIndoorYoga  int64
	bSharedRun   int64
	bOnlySwim    int64
	bSecondRun   int64
}

type activitySeed struct {
	id         int64
	userID     string
	extOwnerID string
	name       string
	actType    string
	sport      string
	start      time.Time
	updatedAt  time.Time
	distance   float64
	movingTime int32
	routeWKT   string
	regions    []int64
}

func seedTenantIsolationFixtures(t *testing.T, tx pgx.Tx) tenantFixtures {
	t.Helper()
	f := tenantFixtures{
		sharedRegion: insertTestRegion(t, tx, "tenant-shared", "cbsa_metro"),
		onlyARegion:  insertTestRegion(t, tx, "tenant-only-a", "county"),
		onlyBRegion:  insertTestRegion(t, tx, "tenant-only-b", "county"),
		aSharedRun:   fixtureID(7001),
		aOnlyRide:    fixtureID(7002),
		aIndoorYoga:  fixtureID(7003),
		bSharedRun:   fixtureID(8001),
		bOnlySwim:    fixtureID(8002),
		bSecondRun:   fixtureID(8003),
	}

	seeds := []activitySeed{
		{
			id: f.aSharedRun, userID: tenantUserA, extOwnerID: "strava-owner-a",
			name: "Sentinel-A-SharedRun", actType: "Run", sport: "Run",
			start:     time.Date(2024, 5, 10, 8, 0, 0, 0, time.UTC),
			updatedAt: time.Date(2024, 5, 10, 9, 0, 0, 0, time.UTC),
			distance:  1111, movingTime: 600, routeWKT: testRouteWKT,
			regions: []int64{f.sharedRegion, f.onlyARegion},
		},
		{
			id: f.aOnlyRide, userID: tenantUserA, extOwnerID: "strava-owner-a",
			name: "Sentinel-A-OnlyRide", actType: "Ride", sport: "Ride",
			start:     time.Date(2024, 5, 12, 8, 0, 0, 0, time.UTC),
			updatedAt: time.Date(2024, 5, 12, 9, 0, 0, 0, time.UTC),
			distance:  2222, movingTime: 1200, routeWKT: testRouteWKT,
			regions: []int64{f.onlyARegion},
		},
		{
			id: f.aIndoorYoga, userID: tenantUserA, extOwnerID: "strava-owner-a",
			name: "Sentinel-A-IndoorYoga", actType: "Workout", sport: "Yoga",
			start:     time.Date(2024, 5, 11, 8, 0, 0, 0, time.UTC),
			updatedAt: time.Date(2024, 5, 11, 9, 0, 0, 0, time.UTC),
			distance:  0, movingTime: 1800,
		},
		{
			// Same date, sport, region, and route geometry as aSharedRun, with strictly
			// newer updated_at so any cross-tenant sum or MAX(updated_at) bleed fails loudly.
			id: f.bSharedRun, userID: tenantUserB, extOwnerID: "strava-owner-b",
			name: "Sentinel-B-SharedRun", actType: "Run", sport: "Run",
			start:     time.Date(2024, 5, 10, 8, 0, 0, 0, time.UTC),
			updatedAt: time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC),
			distance:  7777, movingTime: 2400, routeWKT: testRouteWKT,
			regions: []int64{f.sharedRegion, f.onlyBRegion},
		},
		{
			id: f.bOnlySwim, userID: tenantUserB, extOwnerID: "strava-owner-b",
			name: "Sentinel-B-OnlySwim", actType: "Swim", sport: "Swim",
			start:     time.Date(2023, 8, 15, 7, 0, 0, 0, time.UTC),
			updatedAt: time.Date(2023, 8, 15, 8, 0, 0, 0, time.UTC),
			distance:  3333, movingTime: 900, routeWKT: testRouteWKT,
			regions: []int64{f.onlyBRegion},
		},
		{
			id: f.bSecondRun, userID: tenantUserB, extOwnerID: "strava-owner-b",
			name: "Sentinel-B-SecondRun", actType: "Run", sport: "Run",
			start:     time.Date(2024, 5, 13, 8, 0, 0, 0, time.UTC),
			updatedAt: time.Date(2024, 5, 13, 9, 0, 0, 0, time.UTC),
			distance:  4444, movingTime: 1500,
		},
	}

	ctx := t.Context()
	for i := range seeds {
		s := &seeds[i]
		if _, err := tx.Exec(ctx, `
			INSERT INTO desirelines.activities (
				id, user_id, name, type, sport, start_date_local, year,
				distance, moving_time, elapsed_time, total_elevation_gain, source, updated_at
			) OVERRIDING SYSTEM VALUE VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 10, 'strava', $11)
		`, s.id, s.userID, s.name, s.actType, s.sport, s.start, s.start.Year(),
			s.distance, s.movingTime, s.movingTime+60, s.updatedAt,
		); err != nil {
			t.Fatalf("insert seed %s (%d): %v", s.name, s.id, err)
		}
		insertStravaMapping(t, tx, s.id, s.extOwnerID)
		if s.routeWKT != "" {
			if _, err := tx.Exec(ctx, `
				INSERT INTO desirelines.activity_routes (activity_id, route)
				VALUES ($1, ST_GeomFromText($2, 4326))
			`, s.id, s.routeWKT); err != nil {
				t.Fatalf("insert route %d: %v", s.id, err)
			}
		}
		for _, rid := range s.regions {
			tagActivityRegion(t, tx, s.id, rid)
		}
	}
	return f
}

// TestIntegration_TenantIsolation_AllRepositoryQueries proves two-user (plus
// empty third user) negative tenant isolation across every single read method
// in ActivityRepository, including shared dates/sports/regions/tiles, decoded
// MVT properties at both LOD levels, cursor swapping, and nonnumeric UIDs.
func TestIntegration_TenantIsolation_AllRepositoryQueries(t *testing.T) {
	connString := os.Getenv("POSTGRES_CONNECTION_STRING")
	if connString == "" {
		t.Skip("POSTGRES_CONNECTION_STRING not set, skipping integration tests")
	}

	pool, err := pgxpool.New(t.Context(), connString)
	if err != nil {
		t.Fatalf("failed to create pool: %v", err)
	}
	defer pool.Close()

	// Share one seeded transaction across all subtests, isolating each subtest
	// in its own savepoint (tx.Begin + deferred Rollback) so an error or
	// mutation in one subtest never aborts or leaks into subsequent subtests.
	// Subtests share the underlying pgx.Tx and must not call t.Parallel().
	withTestTxRaw(t, pool, func(tx pgx.Tx, _ *postgres.ActivityRepository) {
		f := seedTenantIsolationFixtures(t, tx)
		runInSavepoint := func(name string, fn func(t *testing.T, subTx pgx.Tx, repo *postgres.ActivityRepository)) {
			t.Run(name, func(t *testing.T) {
				subTx, spErr := tx.Begin(t.Context())
				if spErr != nil {
					t.Fatalf("begin savepoint: %v", spErr)
				}
				defer func() {
					if rbErr := subTx.Rollback(t.Context()); rbErr != nil {
						t.Errorf("rollback savepoint: %v", rbErr)
					}
				}()
				fn(t, subTx, postgres.NewTestActivityRepository(subTx))
			})
		}

		runInSavepoint("GetYearMetadata", func(t *testing.T, _ pgx.Tx, repo *postgres.ActivityRepository) {
			assertYearMetadataIsolation(t, repo)
		})
		runInSavepoint("GetMultiSportMetrics_And_ByDateRange", func(t *testing.T, _ pgx.Tx, repo *postgres.ActivityRepository) {
			assertMetricsIsolation(t, repo)
		})
		runInSavepoint("GetMultiSportDailySummary_And_ByDateRange", func(t *testing.T, _ pgx.Tx, repo *postgres.ActivityRepository) {
			assertDailySummaryIsolation(t, repo, &f)
		})
		runInSavepoint("GetActivityByID", func(t *testing.T, _ pgx.Tx, repo *postgres.ActivityRepository) {
			assertGetActivityByIDIsolation(t, repo, &f)
		})
		runInSavepoint("AggregateActivities_UnfilteredAndFiltered", func(t *testing.T, _ pgx.Tx, repo *postgres.ActivityRepository) {
			assertAggregateIsolation(t, repo)
		})
		runInSavepoint("GetMapRegionSummary_SharedRegion", func(t *testing.T, _ pgx.Tx, repo *postgres.ActivityRepository) {
			assertRegionSummaryIsolation(t, repo, &f)
		})
		runInSavepoint("GetMapDataset_SharedRegion", func(t *testing.T, _ pgx.Tx, repo *postgres.ActivityRepository) {
			assertMapDatasetIsolation(t, repo, &f)
		})
		runInSavepoint("GetMapTile_HighZoomLines_DecodedProperties", func(t *testing.T, _ pgx.Tx, repo *postgres.ActivityRepository) {
			assertHighZoomTileIsolation(t, repo, &f)
		})
		runInSavepoint("GetMapTile_LowZoomPoints_DecodedCounts", func(t *testing.T, _ pgx.Tx, repo *postgres.ActivityRepository) {
			assertLowZoomTileIsolation(t, repo)
		})
		runInSavepoint("ListActivities_Filtered_CursorSwap_And_DeleteBetweenPages", func(t *testing.T, subTx pgx.Tx, repo *postgres.ActivityRepository) {
			assertListActivitiesIsolation(t, subTx, repo, &f)
		})
	})
}

func assertMetadataExpectation(t *testing.T, repo *postgres.ActivityRepository, uid string, year int, wantSports []string, sportKey string, wantDist float64, wantActs int32, wantLastUpdated string) {
	t.Helper()
	meta, err := repo.GetYearMetadata(t.Context(), uid, year)
	if err != nil {
		t.Fatalf("%s GetYearMetadata(%d): %v", uid, year, err)
	}
	if !slices.Equal(meta.Sports, wantSports) {
		t.Errorf("%s (%d) sports = %v, want %v", uid, year, meta.Sports, wantSports)
	}
	if len(wantSports) == 0 && len(meta.Totals) != 0 {
		t.Errorf("%s (%d) expected empty Totals, got %+v", uid, year, meta.Totals)
	}
	if sportKey != "" {
		tot := meta.Totals[sportKey]
		if tot == nil || tot.DistanceMeters == nil || *tot.DistanceMeters != wantDist || tot.Activities != wantActs {
			t.Errorf("%s (%d) %s totals = %+v, want dist=%v acts=%d", uid, year, sportKey, tot, wantDist, wantActs)
		}
	}
	if wantLastUpdated == "" {
		if meta.LastUpdated != nil {
			t.Errorf("%s (%d) LastUpdated = %v, want nil", uid, year, *meta.LastUpdated)
		}
		return
	}
	if meta.LastUpdated == nil || *meta.LastUpdated != wantLastUpdated {
		t.Errorf("%s (%d) LastUpdated = %v, want %q", uid, year, meta.LastUpdated, wantLastUpdated)
	}
}

func assertYearMetadataIsolation(t *testing.T, repo *postgres.ActivityRepository) {
	t.Helper()
	// A sees only A's 2024 sports/totals and A's LastUpdated (not B's newer 2024-06-01).
	assertMetadataExpectation(t, repo, tenantUserA, 2024, []string{"Ride", "Run", "Yoga"}, "Run", 1111, 1, "2024-05-12T09:00:00Z")
	// A querying B-only year 2023 sees zero sports, empty totals, and nil LastUpdated.
	assertMetadataExpectation(t, repo, tenantUserA, 2023, []string{}, "", 0, 0, "")
	// Nonnumeric UID B sees only B's 2024 Run total (7777 + 4444 = 12221) and B's 2023 Swim.
	assertMetadataExpectation(t, repo, tenantUserB, 2024, []string{"Run"}, "Run", 12221, 2, "2024-06-01T12:00:00Z")
	assertMetadataExpectation(t, repo, tenantUserB, 2023, []string{"Swim"}, "Swim", 3333, 1, "2023-08-15T08:00:00Z")
	// Empty user sees no sports, empty totals, and nil LastUpdated.
	assertMetadataExpectation(t, repo, tenantUserEmpty, 2024, []string{}, "", 0, 0, "")
}

func assertMetricsIsolation(t *testing.T, repo *postgres.ActivityRepository) {
	t.Helper()
	ctx := t.Context()
	sports := []string{"Run", "Ride", "Swim"}

	mA, err := repo.GetMultiSportMetrics(ctx, tenantUserA, 2024, sports, time.UTC)
	if err != nil {
		t.Fatalf("userA GetMultiSportMetrics: %v", err)
	}
	assertMetricDay(t, "userA year Run May10", mA["Run"], "2024-05-10", 1111, 1)
	assertMetricDay(t, "userA year Run May13", mA["Run"], "2024-05-13", 1111, 1) // must not include B's May 13 Run
	assertMetricDay(t, "userA year Ride", mA["Ride"], "2024-05-12", 2222, 1)

	mB, err := repo.GetMultiSportMetrics(ctx, tenantUserB, 2024, sports, time.UTC)
	if err != nil {
		t.Fatalf("userB GetMultiSportMetrics: %v", err)
	}
	assertMetricDay(t, "userB year Run May10", mB["Run"], "2024-05-10", 7777, 1)
	assertMetricDay(t, "userB year Run May13", mB["Run"], "2024-05-13", 12221, 2)
	assertMetricDay(t, "userB year Ride", mB["Ride"], "2024-05-12", 0, 0)

	mEmpty, err := repo.GetMultiSportMetrics(ctx, tenantUserEmpty, 2024, sports, time.UTC)
	if err != nil {
		t.Fatalf("userEmpty GetMultiSportMetrics: %v", err)
	}
	assertMetricDay(t, "userEmpty year Run", mEmpty["Run"], "2024-05-13", 0, 0)
	assertMetricDay(t, "userEmpty year Ride", mEmpty["Ride"], "2024-05-13", 0, 0)

	rA, err := repo.GetMultiSportMetricsByDateRange(ctx, tenantUserA, "2024-05-10", "2024-05-13", []string{"Run", "Ride"})
	if err != nil {
		t.Fatalf("userA GetMultiSportMetricsByDateRange: %v", err)
	}
	assertMetricDay(t, "userA range Run", rA["Run"], "2024-05-13", 1111, 1)
	assertMetricDay(t, "userA range Ride", rA["Ride"], "2024-05-13", 2222, 1)

	rB, err := repo.GetMultiSportMetricsByDateRange(ctx, tenantUserB, "2024-05-10", "2024-05-13", []string{"Run", "Ride"})
	if err != nil {
		t.Fatalf("userB GetMultiSportMetricsByDateRange: %v", err)
	}
	assertMetricDay(t, "userB range Run", rB["Run"], "2024-05-13", 12221, 2)
	assertMetricDay(t, "userB range Ride", rB["Ride"], "2024-05-13", 0, 0)

	rEmpty, err := repo.GetMultiSportMetricsByDateRange(ctx, tenantUserEmpty, "2024-05-10", "2024-05-13", []string{"Run", "Ride"})
	if err != nil {
		t.Fatalf("userEmpty GetMultiSportMetricsByDateRange: %v", err)
	}
	assertMetricDay(t, "userEmpty range Run", rEmpty["Run"], "2024-05-13", 0, 0)
	assertMetricDay(t, "userEmpty range Ride", rEmpty["Ride"], "2024-05-13", 0, 0)
}

func assertMetricDay(t *testing.T, label string, sm *generated.SportMetrics, date string, wantDist float64, wantActs int32) {
	t.Helper()
	if sm == nil {
		t.Fatalf("%s: nil SportMetrics", label)
	}
	entry := findMetricsEntry(t, sm.Timeseries, date)
	if entry.Distance == nil || *entry.Distance != wantDist {
		t.Errorf("%s (%s): distance = %v, want %v", label, date, entry.Distance, wantDist)
	}
	if entry.Activities == nil || *entry.Activities != wantActs {
		t.Errorf("%s (%s): activities = %v, want %d", label, date, entry.Activities, wantActs)
	}
}

func assertDailySummaryIsolation(t *testing.T, repo *postgres.ActivityRepository, f *tenantFixtures) {
	t.Helper()
	ctx := t.Context()
	sports := []string{"Run", "Ride"}

	dA, err := repo.GetMultiSportDailySummary(ctx, tenantUserA, 2024, sports, time.UTC)
	if err != nil {
		t.Fatalf("userA GetMultiSportDailySummary: %v", err)
	}
	assertDailyBucket(t, "userA year Run", dA["Run"], "2024-05-10", 1111, []int64{f.aSharedRun})
	if dA["Run"].Daily["2024-05-13"] != nil {
		t.Errorf("userA leaked userB's 2024-05-13 Run: %+v", dA["Run"].Daily["2024-05-13"])
	}

	dB, err := repo.GetMultiSportDailySummary(ctx, tenantUserB, 2024, sports, time.UTC)
	if err != nil {
		t.Fatalf("userB GetMultiSportDailySummary: %v", err)
	}
	assertDailyBucket(t, "userB year Run", dB["Run"], "2024-05-10", 7777, []int64{f.bSharedRun})
	if dB["Ride"] != nil {
		t.Errorf("userB leaked userA's Ride summary: %+v", dB["Ride"])
	}

	dEmpty, err := repo.GetMultiSportDailySummary(ctx, tenantUserEmpty, 2024, sports, time.UTC)
	if err != nil || len(dEmpty) != 0 {
		t.Errorf("userEmpty year daily summary = %+v, %v; want empty", dEmpty, err)
	}

	drA, err := repo.GetMultiSportDailySummaryByDateRange(ctx, tenantUserA, "2024-05-10", "2024-05-13", sports)
	if err != nil {
		t.Fatalf("userA GetMultiSportDailySummaryByDateRange: %v", err)
	}
	assertDailyBucket(t, "userA range Run", drA["Run"], "2024-05-10", 1111, []int64{f.aSharedRun})
	if drA["Run"].Daily["2024-05-13"] != nil {
		t.Errorf("userA range leaked userB's 2024-05-13 Run: %+v", drA["Run"].Daily["2024-05-13"])
	}

	drB, err := repo.GetMultiSportDailySummaryByDateRange(ctx, tenantUserB, "2024-05-10", "2024-05-13", sports)
	if err != nil {
		t.Fatalf("userB GetMultiSportDailySummaryByDateRange: %v", err)
	}
	assertDailyBucket(t, "userB range Run", drB["Run"], "2024-05-10", 7777, []int64{f.bSharedRun})
	assertDailyBucket(t, "userB range Run day2", drB["Run"], "2024-05-13", 4444, []int64{f.bSecondRun})
	if drB["Ride"] != nil {
		t.Errorf("userB range leaked userA's Ride summary: %+v", drB["Ride"])
	}

	drEmpty, err := repo.GetMultiSportDailySummaryByDateRange(ctx, tenantUserEmpty, "2024-05-10", "2024-05-13", sports)
	if err != nil || len(drEmpty) != 0 {
		t.Errorf("userEmpty range daily summary = %+v, %v; want empty", drEmpty, err)
	}
}

func assertDailyBucket(t *testing.T, label string, ds *generated.DailySummary, date string, wantDist float64, wantIDs []int64) {
	t.Helper()
	if ds == nil {
		t.Fatalf("%s: nil DailySummary", label)
	}
	day := ds.Daily[date]
	if day == nil {
		t.Fatalf("%s: missing date %s", label, date)
	}
	if day.DistanceMeters == nil || *day.DistanceMeters != wantDist {
		t.Errorf("%s (%s): distance = %v, want %v", label, date, day.DistanceMeters, wantDist)
	}
	if !slices.Equal(day.ActivityIds, wantIDs) {
		t.Errorf("%s (%s): activityIDs = %v, want %v", label, date, day.ActivityIds, wantIDs)
	}
}

func assertGetActivityByIDIsolation(t *testing.T, repo *postgres.ActivityRepository, f *tenantFixtures) {
	t.Helper()
	ctx := t.Context()

	actA, err := repo.GetActivityByID(ctx, tenantUserA, f.aSharedRun)
	if err != nil || actA == nil || actA.Name != "Sentinel-A-SharedRun" || actA.SourceUrl != stravaActivityPage(f.aSharedRun) {
		t.Fatalf("userA own read = %+v, %v", actA, err)
	}
	actB, err := repo.GetActivityByID(ctx, tenantUserB, f.bSharedRun)
	if err != nil || actB == nil || actB.Name != "Sentinel-B-SharedRun" || actB.SourceUrl != stravaActivityPage(f.bSharedRun) {
		t.Fatalf("userB own read = %+v, %v", actB, err)
	}

	denied := []struct {
		caller string
		id     int64
	}{
		{tenantUserA, f.bSharedRun},
		{tenantUserA, f.bOnlySwim},
		{tenantUserB, f.aSharedRun},
		{tenantUserB, f.aOnlyRide},
		{tenantUserEmpty, f.aSharedRun},
		{tenantUserEmpty, f.bSharedRun},
	}
	for _, tc := range denied {
		got, getErr := repo.GetActivityByID(ctx, tc.caller, tc.id)
		if getErr != nil || got != nil {
			t.Errorf("caller %q reading activity %d = (%+v, %v), want (nil, nil)", tc.caller, tc.id, got, getErr)
		}
	}
}

func assertListActivitiesReadOnlyIsolation(t *testing.T, repo *postgres.ActivityRepository, f *tenantFixtures) *repository.ActivityCursor {
	t.Helper()

	// Filtered queries on shared sport/date range (2024-05 Run) must stay tenant-scoped.
	mayFrom, mayTo := new("2024-05-01"), new("2024-05-31")
	assertListFilter(t, repo, repository.ActivityListFilter{
		UserID: tenantUserA, SportTypes: []string{"Run"}, From: mayFrom, To: mayTo, Limit: 10,
	}, []int64{f.aSharedRun})
	assertListFilter(t, repo, repository.ActivityListFilter{
		UserID: tenantUserB, SportTypes: []string{"Run"}, From: mayFrom, To: mayTo, Limit: 10,
	}, []int64{f.bSecondRun, f.bSharedRun})
	assertListFilter(t, repo, repository.ActivityListFilter{
		UserID: tenantUserEmpty, SportTypes: []string{"Run"}, From: mayFrom, To: mayTo, Limit: 10,
	}, []int64{})

	cursorA := fetchFirstCursor(t, repo, tenantUserA, f.aOnlyRide)
	cursorB := fetchFirstCursor(t, repo, tenantUserB, f.bSecondRun)

	// Cursor swap: B replays A's cursor, A replays B's cursor, Empty replays A's cursor.
	assertListIDsWithCursor(t, repo, tenantUserB, cursorA, []int64{f.bSharedRun, f.bOnlySwim})
	assertListIDsWithCursor(t, repo, tenantUserA, cursorB, []int64{f.aOnlyRide, f.aIndoorYoga, f.aSharedRun})
	assertListIDsWithCursor(t, repo, tenantUserEmpty, cursorA, []int64{})

	// Same-timestamp tie-break swap: aSharedRun (7001) and bSharedRun (8001) share
	// exact start_date_local 2024-05-10T08:00:00Z. Replaying the other user's ID
	// at that shared timestamp must never cross tenants.
	sameTimeBCursor := &repository.ActivityCursor{Timestamp: "2024-05-10T08:00:00Z", ID: f.bSharedRun}
	sameTimeACursor := &repository.ActivityCursor{Timestamp: "2024-05-10T08:00:00Z", ID: f.aSharedRun}
	assertListIDsWithCursor(t, repo, tenantUserA, sameTimeBCursor, []int64{f.aSharedRun})
	assertListIDsWithCursor(t, repo, tenantUserB, sameTimeACursor, []int64{f.bOnlySwim})

	return cursorA
}

func assertListActivitiesIsolation(t *testing.T, tx pgx.Tx, repo *postgres.ActivityRepository, f *tenantFixtures) {
	t.Helper()

	cursorA := assertListActivitiesReadOnlyIsolation(t, repo, f)

	// Delete-between-pages race: delete A's page-1 anchor row, then continue with cursorA.
	if _, delErr := tx.Exec(t.Context(), `DELETE FROM desirelines.activities WHERE id = $1`, f.aOnlyRide); delErr != nil {
		t.Fatalf("delete cursor anchor: %v", delErr)
	}
	assertListIDsWithCursor(t, repo, tenantUserA, cursorA, []int64{f.aIndoorYoga, f.aSharedRun})
}

func fetchFirstCursor(t *testing.T, repo *postgres.ActivityRepository, uid string, wantFirstID int64) *repository.ActivityCursor {
	t.Helper()
	page, err := repo.ListActivities(t.Context(), repository.ActivityListFilter{UserID: uid, Limit: 1})
	if err != nil || len(page.Activities) != 1 || page.Activities[0].Id != wantFirstID || page.NextCursor == nil {
		t.Fatalf("%s page 1 = %+v, %v (want first ID %d + NextCursor)", uid, page, err, wantFirstID)
	}
	if gotURL := page.Activities[0].GetSourceUrl(); gotURL != stravaActivityPage(wantFirstID) {
		t.Errorf("%s page 1 activity %d sourceUrl = %q, want %q", uid, wantFirstID, gotURL, stravaActivityPage(wantFirstID))
	}
	return decodeListCursor(t, *page.NextCursor)
}

func assertListIDsWithCursor(t *testing.T, repo *postgres.ActivityRepository, uid string, cursor *repository.ActivityCursor, wantIDs []int64) {
	t.Helper()
	assertListFilter(t, repo, repository.ActivityListFilter{UserID: uid, Limit: 10, Cursor: cursor}, wantIDs)
}

func assertListFilter(t *testing.T, repo *postgres.ActivityRepository, filter repository.ActivityListFilter, wantIDs []int64) {
	t.Helper()
	resp, err := repo.ListActivities(t.Context(), filter)
	if err != nil {
		t.Fatalf("%s ListActivities: %v", filter.UserID, err)
	}
	if got := collectListIDs(resp.Activities); !slices.Equal(got, wantIDs) {
		t.Errorf("%s list IDs = %v, want %v", filter.UserID, got, wantIDs)
	}
	for _, a := range resp.Activities {
		if a.GetSourceUrl() != stravaActivityPage(a.Id) {
			t.Errorf("%s list activity %d sourceUrl = %q, want %q", filter.UserID, a.Id, a.GetSourceUrl(), stravaActivityPage(a.Id))
		}
	}
}

type wantBucket struct {
	month, sport string
	geo          bool
	count        int32
	dist         float64
}

func assertBucketsMatch(t *testing.T, label string, got []*activitiesv1.ActivityBucket, want []wantBucket) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d buckets (%+v), want %d", label, len(got), got, len(want))
	}
	for i, w := range want {
		b := got[i]
		if b.Month != w.month || b.Sport != w.sport || b.Geographic != w.geo || b.Count != w.count || b.DistanceMeters != w.dist {
			t.Errorf("%s bucket[%d] = %+v, want %+v", label, i, b, w)
		}
	}
}

func assertAggregateIsolation(t *testing.T, repo *postgres.ActivityRepository) {
	t.Helper()
	ctx := t.Context()

	// Unfiltered aggregates prove neither shared buckets (2024-05 Run geo) nor
	// disjoint sports/months (Ride, Yoga, 2023-08 Swim) bleed across tenants.
	aggA, err := repo.AggregateActivities(ctx, repository.ActivityAggregateFilter{UserID: tenantUserA})
	if err != nil {
		t.Fatalf("userA AggregateActivities: %v", err)
	}
	assertBucketsMatch(t, "userA", aggA, []wantBucket{
		{"2024-05", "Ride", true, 1, 2222},
		{"2024-05", "Run", true, 1, 1111},
		{"2024-05", "Yoga", false, 1, 0},
	})

	aggB, err := repo.AggregateActivities(ctx, repository.ActivityAggregateFilter{UserID: tenantUserB})
	if err != nil {
		t.Fatalf("userB AggregateActivities: %v", err)
	}
	assertBucketsMatch(t, "userB", aggB, []wantBucket{
		{"2023-08", "Swim", true, 1, 3333},
		{"2024-05", "Run", false, 1, 4444},
		{"2024-05", "Run", true, 1, 7777},
	})

	aggEmpty, err := repo.AggregateActivities(ctx, repository.ActivityAggregateFilter{UserID: tenantUserEmpty})
	if err != nil || len(aggEmpty) != 0 {
		t.Errorf("userEmpty aggregate = %+v, %v; want empty", aggEmpty, err)
	}

	// Filtered aggregates on the shared 2024-05 Run bucket.
	mayFrom, mayTo := new("2024-05-01"), new("2024-05-31")
	filtA, err := repo.AggregateActivities(ctx, repository.ActivityAggregateFilter{
		UserID: tenantUserA, SportTypes: []string{"Run"}, From: mayFrom, To: mayTo,
	})
	if err != nil {
		t.Fatalf("userA filtered AggregateActivities: %v", err)
	}
	assertBucketsMatch(t, "userA filtered Run", filtA, []wantBucket{
		{"2024-05", "Run", true, 1, 1111},
	})

	filtB, err := repo.AggregateActivities(ctx, repository.ActivityAggregateFilter{
		UserID: tenantUserB, SportTypes: []string{"Run"}, From: mayFrom, To: mayTo,
	})
	if err != nil {
		t.Fatalf("userB filtered AggregateActivities: %v", err)
	}
	assertBucketsMatch(t, "userB filtered Run", filtB, []wantBucket{
		{"2024-05", "Run", false, 1, 4444},
		{"2024-05", "Run", true, 1, 7777},
	})

	filtEmpty, err := repo.AggregateActivities(ctx, repository.ActivityAggregateFilter{
		UserID: tenantUserEmpty, SportTypes: []string{"Run"}, From: mayFrom, To: mayTo,
	})
	if err != nil || len(filtEmpty) != 0 {
		t.Errorf("userEmpty filtered aggregate = %+v, %v; want empty", filtEmpty, err)
	}
}

func assertRegionSummaryIsolation(t *testing.T, repo *postgres.ActivityRepository, f *tenantFixtures) {
	t.Helper()
	ctx := t.Context()
	regA, err := repo.GetMapRegionSummary(ctx, tenantUserA)
	if err != nil {
		t.Fatalf("userA GetMapRegionSummary: %v", err)
	}
	countsA := regionCountMap(regA)
	if len(countsA) != 2 || countsA[f.sharedRegion] != 1 || countsA[f.onlyARegion] != 2 {
		t.Errorf("userA regions = %v, want shared=1 onlyA=2 (must not include userB)", countsA)
	}

	regB, err := repo.GetMapRegionSummary(ctx, tenantUserB)
	if err != nil {
		t.Fatalf("userB GetMapRegionSummary: %v", err)
	}
	countsB := regionCountMap(regB)
	if len(countsB) != 2 || countsB[f.sharedRegion] != 1 || countsB[f.onlyBRegion] != 2 {
		t.Errorf("userB regions = %v, want shared=1 onlyB=2 (must not include userA)", countsB)
	}

	regEmpty, err := repo.GetMapRegionSummary(ctx, tenantUserEmpty)
	if err != nil || len(regEmpty) != 0 {
		t.Errorf("userEmpty regions = %+v, %v; want empty", regEmpty, err)
	}
}

func assertMapDatasetExpectation(t *testing.T, label string, got []*activitiesv1.MapActivity, wantPrefix string, wantRegions map[int64][]int64) {
	t.Helper()
	if len(got) != len(wantRegions) {
		t.Fatalf("%s: got %d map activities, want %d", label, len(got), len(wantRegions))
	}
	for _, a := range got {
		wantReg, ok := wantRegions[a.GetActivityId()]
		if !ok || !strings.HasPrefix(a.GetName(), wantPrefix) {
			t.Errorf("%s: unexpected activity %+v", label, a)
			continue
		}
		wantSorted := slices.Clone(wantReg)
		slices.Sort(wantSorted)
		if !slices.Equal(a.GetRegionIds(), wantSorted) {
			t.Errorf("%s activity %d regionIds = %v, want %v", label, a.GetActivityId(), a.GetRegionIds(), wantSorted)
		}
		if a.GetSourceUrl() != stravaActivityPage(a.GetActivityId()) {
			t.Errorf("%s activity %d sourceUrl = %q, want %q", label, a.GetActivityId(), a.GetSourceUrl(), stravaActivityPage(a.GetActivityId()))
		}
	}
}

func assertMapDatasetIsolation(t *testing.T, repo *postgres.ActivityRepository, f *tenantFixtures) {
	t.Helper()
	ctx := t.Context()

	dsA, err := repo.GetMapDataset(ctx, tenantUserA)
	if err != nil {
		t.Fatalf("userA GetMapDataset: %v", err)
	}
	assertMapDatasetExpectation(t, "userA", dsA, "Sentinel-A-", map[int64][]int64{
		f.aSharedRun: {f.sharedRegion, f.onlyARegion},
		f.aOnlyRide:  {f.onlyARegion},
	})

	dsB, err := repo.GetMapDataset(ctx, tenantUserB)
	if err != nil {
		t.Fatalf("userB GetMapDataset: %v", err)
	}
	assertMapDatasetExpectation(t, "userB", dsB, "Sentinel-B-", map[int64][]int64{
		f.bSharedRun: {f.sharedRegion, f.onlyBRegion},
		f.bOnlySwim:  {f.onlyBRegion},
	})

	dsEmpty, err := repo.GetMapDataset(ctx, tenantUserEmpty)
	if err != nil || len(dsEmpty) != 0 {
		t.Errorf("userEmpty dataset = %+v, %v; want empty", dsEmpty, err)
	}
}

func assertHighZoomTileIsolation(t *testing.T, repo *postgres.ActivityRepository, f *tenantFixtures) {
	t.Helper()
	ctx := t.Context()
	hx, hy := tileXY(-30.0, 0.5, 10)

	tileA, err := repo.GetMapTile(ctx, tenantUserA, 10, hx, hy)
	if err != nil {
		t.Fatalf("userA GetMapTile(z10): %v", err)
	}
	assertDecodedRoutesTile(t, "userA z10", tileA, "Sentinel-A-", []int64{f.aSharedRun, f.aOnlyRide})

	tileB, err := repo.GetMapTile(ctx, tenantUserB, 10, hx, hy)
	if err != nil {
		t.Fatalf("userB GetMapTile(z10): %v", err)
	}
	assertDecodedRoutesTile(t, "userB z10", tileB, "Sentinel-B-", []int64{f.bSharedRun, f.bOnlySwim})

	tileEmpty, err := repo.GetMapTile(ctx, tenantUserEmpty, 10, hx, hy)
	if err != nil || len(tileEmpty) != 0 {
		t.Errorf("userEmpty z10 tile = %d bytes, err=%v; want 0 bytes", len(tileEmpty), err)
	}
}

func assertDecodedRoutesTile(t *testing.T, label string, tile []byte, wantPrefix string, wantIDs []int64) {
	t.Helper()
	layers, err := mvt.Decode(tile)
	if err != nil {
		t.Fatalf("%s: decode MVT: %v", label, err)
	}
	if len(layers) != 1 || layers[0].Name != "routes" {
		t.Fatalf("%s: layers = %+v, want single 'routes' layer", label, layers)
	}
	var gotIDs []int64
	for _, feat := range layers[0].Features {
		name, okStr := mvt.String(feat.Properties["name"])
		if !okStr || !strings.HasPrefix(name, wantPrefix) {
			t.Errorf("%s: leaked or invalid feature name %q (want prefix %q)", label, name, wantPrefix)
		}
		id, okInt := mvt.Int64(feat.Properties["activity_id"])
		if !okInt {
			t.Errorf("%s: missing integer activity_id in %+v", label, feat.Properties)
			continue
		}
		gotIDs = append(gotIDs, id)
	}
	slices.Sort(gotIDs)
	wantSorted := slices.Clone(wantIDs)
	slices.Sort(wantSorted)
	if !slices.Equal(gotIDs, wantSorted) {
		t.Errorf("%s: decoded activity_ids = %v, want %v", label, gotIDs, wantSorted)
	}
}

func assertLowZoomTileIsolation(t *testing.T, repo *postgres.ActivityRepository) {
	t.Helper()
	ctx := t.Context()
	lx, ly := tileXY(-30.0, 0.5, 2)

	tileA, err := repo.GetMapTile(ctx, tenantUserA, 2, lx, ly)
	if err != nil {
		t.Fatalf("userA GetMapTile(z2): %v", err)
	}
	assertDecodedPointCounts(t, "userA z2", tileA, map[string]int64{"Run": 1, "Ride": 1})

	tileB, err := repo.GetMapTile(ctx, tenantUserB, 2, lx, ly)
	if err != nil {
		t.Fatalf("userB GetMapTile(z2): %v", err)
	}
	assertDecodedPointCounts(t, "userB z2", tileB, map[string]int64{"Run": 1, "Swim": 1})

	tileEmpty, err := repo.GetMapTile(ctx, tenantUserEmpty, 2, lx, ly)
	if err != nil || len(tileEmpty) != 0 {
		t.Errorf("userEmpty z2 tile = %d bytes, err=%v; want 0 bytes", len(tileEmpty), err)
	}
}

func assertDecodedPointCounts(t *testing.T, label string, tile []byte, want map[string]int64) {
	t.Helper()
	layers, err := mvt.Decode(tile)
	if err != nil {
		t.Fatalf("%s: decode MVT: %v", label, err)
	}
	if len(layers) != 1 || layers[0].Name != "route_points" {
		t.Fatalf("%s: layers = %+v, want single 'route_points' layer", label, layers)
	}
	got := make(map[string]int64, len(layers[0].Features))
	for _, feat := range layers[0].Features {
		sport, okStr := mvt.String(feat.Properties["sport"])
		if !okStr {
			t.Errorf("%s: missing string sport in %+v", label, feat.Properties)
			continue
		}
		cnt, okInt := mvt.Int64(feat.Properties["activity_count"])
		if !okInt {
			t.Errorf("%s: missing integer activity_count in %+v", label, feat.Properties)
			continue
		}
		got[sport] += cnt
	}
	if len(got) != len(want) {
		t.Fatalf("%s: decoded sport counts = %v, want %v", label, got, want)
	}
	for sport, wantCnt := range want {
		if got[sport] != wantCnt {
			t.Errorf("%s: sport %q count = %d, want %d", label, sport, got[sport], wantCnt)
		}
	}
}

func collectListIDs(acts []*activitiesv1.ActivitySummary) []int64 {
	ids := make([]int64, len(acts))
	for i, a := range acts {
		ids[i] = a.Id
	}
	return ids
}

func regionCountMap(regs []repository.RegionSummary) map[int64]int {
	m := make(map[int64]int, len(regs))
	for _, r := range regs {
		m[r.RegionID] = r.ActivityCount
	}
	return m
}
