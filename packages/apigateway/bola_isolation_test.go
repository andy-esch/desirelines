package apigateway_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/testutil"
	"github.com/andy-esch/desirelines/packages/apigateway/middleware"
	"github.com/andy-esch/desirelines/packages/apigateway/repository"
	"github.com/andy-esch/desirelines/packages/apigateway/types/generated"
	activitiesv1 "github.com/andy-esch/desirelines/packages/apigateway/types/generated/activitiesv1"
	"github.com/go-chi/chi/v5"
	"google.golang.org/protobuf/proto"
)

const (
	bolaUserA     = "900000101"                 // legacy numeric UID
	bolaUserB     = "uid-indep-nonnumeric-b9f2" // independent nonnumeric UID
	bolaUserEmpty = "uid-indep-empty-c000"      // allowlisted user with zero rows
	bolaUserDeny  = "uid-not-allowlisted"

	bolaActA int64 = 7001
	bolaActB int64 = 8001

	bolaTileMarkerA = "mvt-tile-user-a"
	bolaTileMarkerB = "mvt-tile-user-b"

	directObjectRoute = "GET /v1/activities/{id}"
	mapTileRoute      = "GET /v1/activities/map/tiles/{z}/{x}/{y}"
)

type routeSpec struct {
	class      string // "public", "operational-iam", "oauth", "identity-only", "authenticated-user", "authenticated-dev-only"
	samplePath string // concrete GET path for auth/allowlist enforcement checks
}

// routeInventory classifies every route registered by server.NewRouter.
// Adding a route to server.NewRouter fails TestRouteClassificationInventory
// until it is classified here and either covered by a cross-user BOLA case
// or explicitly listed in exemptStaticUserRoutes.
var routeInventory = map[string]routeSpec{
	"GET /health":                              {class: "public"},
	"GET /ready":                               {class: "operational-iam"},
	"GET /auth/strava":                         {class: "oauth"},
	"GET /auth/strava/start":                   {class: "oauth"},
	"GET /auth/callback":                       {class: "oauth"},
	"GET /v1/sports/config":                    {class: "public"},
	"POST /v1/identity/sign-in-link":           {class: "public"},
	"POST /v1/identity/admission":              {class: "identity-only"},
	"POST /v1/identity/deletion":               {class: "identity-only"},
	"GET /v1/activities/{year}/metadata":       {class: "authenticated-user", samplePath: "/v1/activities/2024/metadata"},
	"GET /v1/activities/{year}/metrics":        {class: "authenticated-user", samplePath: "/v1/activities/2024/metrics?sport=cycling"},
	"GET /v1/activities/{year}/source":         {class: "authenticated-user", samplePath: "/v1/activities/2024/source?sport=cycling"},
	"GET /v1/activities/map/regions":           {class: "authenticated-user", samplePath: "/v1/activities/map/regions"},
	"GET /v1/activities/map/tiles.json":        {class: "authenticated-user", samplePath: "/v1/activities/map/tiles.json"},
	"GET /v1/activities/map/tiles/{z}/{x}/{y}": {class: "authenticated-user", samplePath: "/v1/activities/map/tiles/10/300/500"},
	"GET /v1/activities/map/dataset":           {class: "authenticated-user", samplePath: "/v1/activities/map/dataset"},
	"GET /v1/activities/summary":               {class: "authenticated-user", samplePath: "/v1/activities/summary"},
	"GET /v1/activities":                       {class: "authenticated-user", samplePath: "/v1/activities"},
	"GET /v1/activities/{id}":                  {class: "authenticated-user", samplePath: "/v1/activities/7001"},
	"GET /v1/__synthetic_fault__":              {class: "authenticated-dev-only", samplePath: "/v1/__synthetic_fault__?code=500"},
}

// exemptStaticUserRoutes lists authenticated-user routes that return static
// metadata (no per-user repository query). Auth/allowlist and cache headers
// are still checked, while per-user payload assertions do not apply.
var exemptStaticUserRoutes = map[string]bool{
	"GET /v1/activities/map/tiles.json": true,
}

// TestRouteClassificationInventory walks the live chi router and verifies:
//  1. Every registered route is classified in routeInventory (and dev-only
//     routes are omitted when EnableSyntheticFaults is false).
//  2. Every route classified as authenticated-* rejects unauthenticated (401)
//     and unallowlisted (403) callers.
//  3. Every route classified as authenticated-user is exercised by at least one
//     cross-user BOLA case or explicitly listed in exemptStaticUserRoutes.
func TestRouteClassificationInventory(t *testing.T) {
	devRouter := newBOLARouter(t, newScopedMockRepo(), true)
	assertRouteSetsEqual(t, "dev router", walkRoutes(t, devRouter), routeInventory)

	prodRouter := newBOLARouter(t, newScopedMockRepo(), false)
	wantProd := make(map[string]routeSpec, len(routeInventory))
	for k, spec := range routeInventory {
		if spec.class != "authenticated-dev-only" {
			wantProd[k] = spec
		}
	}
	assertRouteSetsEqual(t, "prod router", walkRoutes(t, prodRouter), wantProd)

	w := serveAuthed(prodRouter, "/v1/__synthetic_fault__", "token-a")
	if w.Code != http.StatusNotFound {
		t.Errorf("prod /v1/__synthetic_fault__ status = %d, want 404", w.Code)
	}

	coveredRoutes := map[string]bool{
		directObjectRoute: true,
		mapTileRoute:      true,
	}
	for _, tc := range isolatedJSONRoutes {
		coveredRoutes[tc.route] = true
	}

	for route, spec := range routeInventory {
		if !strings.HasPrefix(spec.class, "authenticated-") {
			continue
		}
		if spec.samplePath == "" {
			t.Fatalf("authenticated route %q missing samplePath in routeInventory", route)
		}
		wNoAuth := httptest.NewRecorder()
		devRouter.ServeHTTP(wNoAuth, httptest.NewRequest(http.MethodGet, spec.samplePath, nil))
		if wNoAuth.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s: status=%d, want 401", spec.samplePath, wNoAuth.Code)
		}
		wDeny := serveAuthed(devRouter, spec.samplePath, "token-deny")
		if wDeny.Code != http.StatusForbidden {
			t.Errorf("unallowlisted %s: status=%d, want 403", spec.samplePath, wDeny.Code)
		}
		if spec.class == "authenticated-user" && !coveredRoutes[route] && !exemptStaticUserRoutes[route] {
			t.Errorf("authenticated-user route %q has no cross-user BOLA case and is not in exemptStaticUserRoutes", route)
		}
	}
}

func walkRoutes(t *testing.T, r chi.Router) map[string]struct{} {
	t.Helper()
	got := make(map[string]struct{})
	err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		got[method+" "+route] = struct{}{}
		return nil
	})
	if err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	return got
}

func assertRouteSetsEqual(t *testing.T, label string, got map[string]struct{}, want map[string]routeSpec) {
	t.Helper()
	for r := range got {
		if _, ok := want[r]; !ok {
			t.Errorf("%s: unclassified route %q; classify and add to BOLA suite", label, r)
		}
	}
	for r := range want {
		if _, ok := got[r]; !ok {
			t.Errorf("%s: expected route %q not registered", label, r)
		}
	}
}

// scopedMockRepo is a thread-safe, tenant-scoped in-memory ActivityRepository.
// Both User A and User B own overlapping 2024 cycling data with distinct
// sentinels (IDs 7001 vs 8001, distances 1111 vs 7777, names Sentinel-A-Ride vs
// Sentinel-B-Ride, regions Region-A vs Region-B) so every shared URL has both
// positive caller assertions and negative cross-tenant assertions.
type scopedMockRepo struct {
	testutil.ActivityRepository
	mu         sync.Mutex
	seenUsers  []string
	activities map[int64]struct {
		owner string
		act   *activitiesv1.Activity
	}
}

func newScopedMockRepo() *scopedMockRepo {
	return &scopedMockRepo{
		activities: map[int64]struct {
			owner string
			act   *activitiesv1.Activity
		}{
			bolaActA: {
				owner: bolaUserA,
				act: &activitiesv1.Activity{
					Id: bolaActA, Name: "Sentinel-A-Ride", Type: "Ride", Sport: "Ride",
					StartDateLocal: "2024-05-10T08:00:00Z", DistanceMeters: 1111, MovingTimeSeconds: 600,
				},
			},
			bolaActB: {
				owner: bolaUserB,
				act: &activitiesv1.Activity{
					Id: bolaActB, Name: "Sentinel-B-Ride", Type: "Ride", Sport: "Ride",
					StartDateLocal: "2024-05-10T08:00:00Z", DistanceMeters: 7777, MovingTimeSeconds: 2400,
				},
			},
		},
	}
}

func (r *scopedMockRepo) recordUser(userID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seenUsers = append(r.seenUsers, userID)
}

func (r *scopedMockRepo) lastUser() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.seenUsers) == 0 {
		return ""
	}
	return r.seenUsers[len(r.seenUsers)-1]
}

func (r *scopedMockRepo) GetYearMetadata(_ context.Context, userID string, year int) (*generated.YearMetadata, error) {
	r.recordUser(userID)
	meta := &generated.YearMetadata{
		Year:               int32(year), //nolint:gosec // test years are bounded 2000-2050
		Sports:             []string{},
		Totals:             map[string]*generated.SportTotals{},
		AggregationVersion: "2.0",
	}
	if year != 2024 {
		return meta, nil
	}
	switch userID {
	case bolaUserA:
		meta.Sports = []string{"Ride"}
		meta.Totals["Ride"] = &generated.SportTotals{Activities: 1, DistanceMeters: new(1111.0)}
	case bolaUserB:
		meta.Sports = []string{"Ride"}
		meta.Totals["Ride"] = &generated.SportTotals{Activities: 1, DistanceMeters: new(7777.0)}
	}
	return meta, nil
}

func (r *scopedMockRepo) GetMultiSportMetrics(_ context.Context, userID string, year int, sportTypes []string, _ *time.Location) (map[string]*generated.SportMetrics, error) {
	r.recordUser(userID)
	out := make(map[string]*generated.SportMetrics, len(sportTypes))
	for _, s := range sportTypes {
		dist := 0.0
		if year == 2024 && s == "Ride" {
			switch userID {
			case bolaUserA:
				dist = 1111
			case bolaUserB:
				dist = 7777
			}
		}
		out[s] = &generated.SportMetrics{
			Timeseries: []*generated.CumulativeMetricsEntry{{Date: fmt.Sprintf("%d-05-10", year), Distance: &dist}},
		}
	}
	return out, nil
}

func (r *scopedMockRepo) GetMultiSportMetricsByDateRange(ctx context.Context, userID, _, _ string, sportTypes []string) (map[string]*generated.SportMetrics, error) {
	return r.GetMultiSportMetrics(ctx, userID, 2024, sportTypes, time.UTC)
}

func (r *scopedMockRepo) GetMultiSportDailySummary(_ context.Context, userID string, year int, _ []string, _ *time.Location) (map[string]*generated.DailySummary, error) {
	r.recordUser(userID)
	out := make(map[string]*generated.DailySummary)
	if year != 2024 {
		return out, nil
	}
	switch userID {
	case bolaUserA:
		out["Ride"] = &generated.DailySummary{
			Daily: map[string]*generated.DailyActivity{"2024-05-10": {Activities: 1, ActivityIds: []int64{bolaActA}}},
		}
	case bolaUserB:
		out["Ride"] = &generated.DailySummary{
			Daily: map[string]*generated.DailyActivity{"2024-05-10": {Activities: 1, ActivityIds: []int64{bolaActB}}},
		}
	}
	return out, nil
}

func (r *scopedMockRepo) GetMultiSportDailySummaryByDateRange(ctx context.Context, userID, _, _ string, sportTypes []string) (map[string]*generated.DailySummary, error) {
	return r.GetMultiSportDailySummary(ctx, userID, 2024, sportTypes, time.UTC)
}

func (r *scopedMockRepo) GetActivityByID(_ context.Context, userID string, id int64) (*activitiesv1.Activity, error) {
	r.recordUser(userID)
	entry, ok := r.activities[id]
	if !ok || entry.owner != userID {
		return nil, nil
	}
	cp, ok := proto.Clone(entry.act).(*activitiesv1.Activity)
	if !ok {
		return nil, nil
	}
	return cp, nil
}

func (r *scopedMockRepo) ListActivities(_ context.Context, filter repository.ActivityListFilter) (*activitiesv1.ListActivitiesResponse, error) {
	r.recordUser(filter.UserID)
	var list []*activitiesv1.ActivitySummary
	for _, entry := range r.activities {
		if entry.owner != filter.UserID {
			continue
		}
		list = append(list, &activitiesv1.ActivitySummary{
			Id: entry.act.Id, Name: entry.act.Name, Type: entry.act.Type, Sport: entry.act.Sport,
			StartDateLocal: entry.act.StartDateLocal, DistanceMeters: entry.act.DistanceMeters,
		})
	}
	return &activitiesv1.ListActivitiesResponse{Activities: list}, nil
}

func (r *scopedMockRepo) AggregateActivities(_ context.Context, filter repository.ActivityAggregateFilter) ([]*activitiesv1.ActivityBucket, error) {
	r.recordUser(filter.UserID)
	switch filter.UserID {
	case bolaUserA:
		return []*activitiesv1.ActivityBucket{{Month: "2024-05", Sport: "Ride", Geographic: true, Count: 1, DistanceMeters: 1111}}, nil
	case bolaUserB:
		return []*activitiesv1.ActivityBucket{{Month: "2024-05", Sport: "Ride", Geographic: true, Count: 1, DistanceMeters: 7777}}, nil
	default:
		return nil, nil
	}
}

func (r *scopedMockRepo) GetMapRegionSummary(_ context.Context, userID string) ([]repository.RegionSummary, error) {
	r.recordUser(userID)
	switch userID {
	case bolaUserA:
		return []repository.RegionSummary{{RegionID: 10, Name: "Region-A", Kind: "cbsa_metro", ActivityCount: 1}}, nil
	case bolaUserB:
		return []repository.RegionSummary{{RegionID: 20, Name: "Region-B", Kind: "cbsa_metro", ActivityCount: 1}}, nil
	default:
		return []repository.RegionSummary{}, nil
	}
}

func (r *scopedMockRepo) GetMapDataset(_ context.Context, userID string) ([]*activitiesv1.MapActivity, error) {
	r.recordUser(userID)
	switch userID {
	case bolaUserA:
		return []*activitiesv1.MapActivity{{ActivityId: bolaActA, Name: "Sentinel-A-Ride", Sport: "Ride", RegionIds: []int64{10}}}, nil
	case bolaUserB:
		return []*activitiesv1.MapActivity{{ActivityId: bolaActB, Name: "Sentinel-B-Ride", Sport: "Ride", RegionIds: []int64{20}}}, nil
	default:
		return []*activitiesv1.MapActivity{}, nil
	}
}

func (r *scopedMockRepo) GetMapTile(_ context.Context, userID string, _, _, _ int) ([]byte, error) {
	r.recordUser(userID)
	switch userID {
	case bolaUserA:
		return []byte(bolaTileMarkerA), nil
	case bolaUserB:
		return []byte(bolaTileMarkerB), nil
	default:
		return nil, nil
	}
}

func newBOLARouter(t *testing.T, repo repository.ActivityRepository, enableSynthetic bool) chi.Router {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	verifier := &twoIdentityTokenVerifier{
		tokens: map[string]string{
			"token-a":     bolaUserA,
			"token-b":     bolaUserB,
			"token-empty": bolaUserEmpty,
			"token-deny":  bolaUserDeny,
		},
	}
	access := &mutableAccessChecker{
		allowed: map[string]bool{
			bolaUserA:     true,
			bolaUserB:     true,
			bolaUserEmpty: true,
		},
	}
	authMW, err := middleware.NewAuthMiddleware(verifier, access, logger, nil, nil, nil)
	if err != nil {
		t.Fatalf("NewAuthMiddleware: %v", err)
	}
	return newTestRouterWithSynthetic(repo, authMW, []string{"https://app.example.com"}, enableSynthetic, logger)
}

func TestBOLA_CrossIdentityIsolation(t *testing.T) {
	router := newBOLARouter(t, newScopedMockRepo(), false)

	t.Run("direct object isolation and error parity", func(t *testing.T) {
		assertDirectObjectIsolation(t, router)
	})

	t.Run("json routes isolation", func(t *testing.T) {
		assertJSONRoutesIsolation(t, router)
	})

	t.Run("map tile isolation", func(t *testing.T) {
		const path = "/v1/activities/map/tiles/10/300/500"
		assertTileForUser(t, router, path, "token-a", bolaTileMarkerA, bolaTileMarkerB)
		assertTileForUser(t, router, path, "token-b", bolaTileMarkerB, bolaTileMarkerA)
		wEmpty := serveAuthed(router, path, "token-empty")
		if wEmpty.Code != http.StatusOK || wEmpty.Body.Len() != 0 {
			t.Errorf("empty user tile: status=%d bytes=%d, want 200 and 0 bytes", wEmpty.Code, wEmpty.Body.Len())
		}
		assertCacheIsolationHeader(t, "empty tile", wEmpty)
	})
}

// assertDirectObjectIsolation verifies positive own-object reads and pins the
// handler's 404 error-shape parity. Because scopedMockRepo returns (nil, nil)
// for both "other user" and "nonexistent", SQL-level indistinguishability is
// proved in adapters/postgres/tenant_isolation_integration_test.go.
func assertDirectObjectIsolation(t *testing.T, router http.Handler) {
	t.Helper()
	wAOwn := serveAuthed(router, fmt.Sprintf("/v1/activities/%d", bolaActA), "token-a")
	if wAOwn.Code != http.StatusOK || !strings.Contains(wAOwn.Body.String(), "Sentinel-A-Ride") {
		t.Fatalf("A own activity: status=%d body=%s", wAOwn.Code, wAOwn.Body.String())
	}
	assertCacheIsolationHeader(t, "A own activity", wAOwn)

	wBOwn := serveAuthed(router, fmt.Sprintf("/v1/activities/%d", bolaActB), "token-b")
	if wBOwn.Code != http.StatusOK || !strings.Contains(wBOwn.Body.String(), "Sentinel-B-Ride") {
		t.Fatalf("B own activity (nonnumeric UID): status=%d body=%s", wBOwn.Code, wBOwn.Body.String())
	}
	assertCacheIsolationHeader(t, "B own activity", wBOwn)

	wANone := serveAuthed(router, "/v1/activities/999999999", "token-a")
	assertIdenticalNotFound(t, "A->B vs A->nonexistent",
		serveAuthed(router, fmt.Sprintf("/v1/activities/%d", bolaActB), "token-a"), wANone)
	assertIdenticalNotFound(t, "B->A vs A->nonexistent",
		serveAuthed(router, fmt.Sprintf("/v1/activities/%d", bolaActA), "token-b"), wANone)
	assertIdenticalNotFound(t, "Empty->A vs A->nonexistent",
		serveAuthed(router, fmt.Sprintf("/v1/activities/%d", bolaActA), "token-empty"), wANone)
}

type isolatedJSONRoute struct {
	name  string
	route string // registered chi route key in routeInventory
	path  string
	wantA string
	wantB string
}

var isolatedJSONRoutes = []isolatedJSONRoute{
	{"metadata 2024", "GET /v1/activities/{year}/metadata", "/v1/activities/2024/metadata", "1111", "7777"},
	{"metrics cycling", "GET /v1/activities/{year}/metrics", "/v1/activities/2024/metrics?sport=cycling", "1111", "7777"},
	{"metrics date-range", "GET /v1/activities/{year}/metrics", "/v1/activities/2024/metrics?sport=cycling&from=2024-05-01&to=2024-05-31", "1111", "7777"},
	{"metrics multi-sport", "GET /v1/activities/{year}/metrics", "/v1/activities/2024/metrics?sports=cycling,running", "1111", "7777"},
	{"source cycling", "GET /v1/activities/{year}/source", "/v1/activities/2024/source?sport=cycling", "7001", "8001"},
	{"source date-range", "GET /v1/activities/{year}/source", "/v1/activities/2024/source?sport=cycling&from=2024-05-01&to=2024-05-31", "7001", "8001"},
	{"source multi-sport", "GET /v1/activities/{year}/source", "/v1/activities/2024/source?sports=cycling,running", "7001", "8001"},
	{"list activities", "GET /v1/activities", "/v1/activities", "Sentinel-A-Ride", "Sentinel-B-Ride"},
	{"activity summary", "GET /v1/activities/summary", "/v1/activities/summary", "1111", "7777"},
	{"map regions", "GET /v1/activities/map/regions", "/v1/activities/map/regions", "Region-A", "Region-B"},
	{"map dataset", "GET /v1/activities/map/dataset", "/v1/activities/map/dataset", "Sentinel-A-Ride", "Sentinel-B-Ride"},
}

func assertJSONRoutesIsolation(t *testing.T, router http.Handler) {
	t.Helper()
	for _, tc := range isolatedJSONRoutes {
		t.Run(tc.name, func(t *testing.T) {
			wA := serveAuthed(router, tc.path, "token-a")
			wB := serveAuthed(router, tc.path, "token-b")
			wE := serveAuthed(router, tc.path, "token-empty")
			if wA.Code != http.StatusOK || wB.Code != http.StatusOK || wE.Code != http.StatusOK {
				t.Fatalf("statuses A=%d B=%d Empty=%d, want all 200", wA.Code, wB.Code, wE.Code)
			}
			assertCacheIsolationHeader(t, tc.name+" (A)", wA)
			assertCacheIsolationHeader(t, tc.name+" (B)", wB)
			assertCacheIsolationHeader(t, tc.name+" (Empty)", wE)

			bodyA, bodyB, bodyE := wA.Body.String(), wB.Body.String(), wE.Body.String()
			if !strings.Contains(bodyA, tc.wantA) || strings.Contains(bodyA, tc.wantB) {
				t.Errorf("user A mismatch (want %q, forbid %q): %s", tc.wantA, tc.wantB, bodyA)
			}
			if !strings.Contains(bodyB, tc.wantB) || strings.Contains(bodyB, tc.wantA) {
				t.Errorf("user B mismatch (want %q, forbid %q): %s", tc.wantB, tc.wantA, bodyB)
			}
			if strings.Contains(bodyE, tc.wantA) || strings.Contains(bodyE, tc.wantB) {
				t.Errorf("empty user leaked tenant data: %s", bodyE)
			}
		})
	}
}

func TestBOLA_IdentitySpoofingAndTampering(t *testing.T) {
	repo := newScopedMockRepo()
	router := newBOLARouter(t, repo, false)

	t.Run("client-supplied identity params and headers ignored", func(t *testing.T) {
		req := authedRequest("/v1/activities?user_id="+bolaUserB+"&uid="+bolaUserB+"&athlete_id="+bolaUserB, "token-a", "")
		req.Header.Set("X-User-Id", bolaUserB)
		req.Header.Set("X-Authenticated-User", bolaUserB)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		if got := repo.lastUser(); got != bolaUserA {
			t.Errorf("repo received userID = %q, want token UID %q", got, bolaUserA)
		}
		if !strings.Contains(w.Body.String(), "Sentinel-A-Ride") || strings.Contains(w.Body.String(), "Sentinel-B-Ride") {
			t.Errorf("unexpected response body: %s", w.Body.String())
		}
	})

	t.Run("cross-tenant cursor stays scoped to caller", func(t *testing.T) {
		cursorB := base64.URLEncoding.EncodeToString([]byte(fmt.Sprintf("2024-05-10T08:00:00Z|%d", bolaActB)))
		w := serveAuthed(router, "/v1/activities?cursor="+cursorB, "token-a")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		if got := repo.lastUser(); got != bolaUserA {
			t.Errorf("repo received userID = %q, want %q", got, bolaUserA)
		}
		if strings.Contains(w.Body.String(), "Sentinel-B-Ride") {
			t.Errorf("cross-tenant cursor leaked user B data: %s", w.Body.String())
		}
	})

	t.Run("plus-prefixed other tenant ID rejected without leak", func(t *testing.T) {
		wPlus := serveAuthed(router, fmt.Sprintf("/v1/activities/+%d", bolaActB), "token-a")
		if wPlus.Code == http.StatusOK || strings.Contains(wPlus.Body.String(), "Sentinel-B") {
			t.Fatalf("+otherID: status=%d body=%s, want non-200 without tenant data", wPlus.Code, wPlus.Body.String())
		}
		if wPlus.Code == http.StatusNotFound {
			wBaseline := serveAuthed(router, "/v1/activities/999999999", "token-a")
			assertIdenticalNotFound(t, "+otherID vs nonexistent", wPlus, wBaseline)
		}
	})

	for _, tc := range []struct {
		name string
		path string
	}{
		{"activity id int64 overflow", "/v1/activities/99999999999999999999"},
		{"activity id encoded slash", fmt.Sprintf("/v1/activities/%d%%2F%d", bolaActA, bolaActB)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := serveAuthed(router, tc.path, "token-a")
			if w.Code != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400 (body=%s)", tc.path, w.Code, w.Body.String())
			}
		})
	}
}

func TestBOLA_ConcurrentAlternatingIdentities(t *testing.T) {
	router := newBOLARouter(t, newScopedMockRepo(), false)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			isB := i%2 == 1
			token := "token-a"
			ownActPath, ownName, otherName := fmt.Sprintf("/v1/activities/%d", bolaActA), "Sentinel-A-Ride", "Sentinel-B-Ride"
			wantTile, forbidTile := bolaTileMarkerA, bolaTileMarkerB
			if isB {
				token = "token-b"
				ownActPath, ownName, otherName = fmt.Sprintf("/v1/activities/%d", bolaActB), "Sentinel-B-Ride", "Sentinel-A-Ride"
				wantTile, forbidTile = bolaTileMarkerB, bolaTileMarkerA
			}
			for _, tc := range isolatedJSONRoutes {
				want, forbid := tc.wantA, tc.wantB
				if isB {
					want, forbid = tc.wantB, tc.wantA
				}
				w := serveAuthed(router, tc.path, token)
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) || strings.Contains(w.Body.String(), forbid) {
					t.Errorf("iter %d %s (%s): status=%d want=%q forbid=%q", i, tc.path, token, w.Code, want, forbid)
				}
			}
			wOwn := serveAuthed(router, ownActPath, token)
			if wOwn.Code != http.StatusOK || !strings.Contains(wOwn.Body.String(), ownName) || strings.Contains(wOwn.Body.String(), otherName) {
				t.Errorf("iter %d %s (%s): status=%d body=%s", i, ownActPath, token, wOwn.Code, wOwn.Body.String())
			}
			assertTileForUser(t, router, "/v1/activities/map/tiles/10/300/500", token, wantTile, forbidTile)
		})
	}
	wg.Wait()
}

func serveAuthed(router http.Handler, path, token string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	router.ServeHTTP(w, authedRequest(path, token, "https://app.example.com"))
	return w
}

// assertCacheIsolationHeader verifies every authenticated 200 response either
// disables caching (no-store) or isolates private caches by Authorization.
func assertCacheIsolationHeader(t *testing.T, label string, w *httptest.ResponseRecorder) {
	t.Helper()
	cc := w.Header().Get("Cache-Control")
	if strings.Contains(cc, "no-store") {
		return
	}
	if !strings.Contains(cc, "private") {
		t.Errorf("%s: Cache-Control = %q, want no-store or private", label, cc)
	}
	if !testutil.HeaderHasToken(w.Header(), "Vary", "Authorization") {
		t.Errorf("%s: Vary = %v, want Authorization alongside Cache-Control %q", label, w.Header().Values("Vary"), cc)
	}
}

func assertIdenticalNotFound(t *testing.T, label string, got, baseline *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != http.StatusNotFound || baseline.Code != http.StatusNotFound {
		t.Fatalf("%s: status got=%d baseline=%d, want 404", label, got.Code, baseline.Code)
	}
	if got.Header().Get("Cache-Control") != "no-store" || baseline.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s: Cache-Control got=%q baseline=%q, want no-store", label, got.Header().Get("Cache-Control"), baseline.Header().Get("Cache-Control"))
	}
	var gotBody, baseBody map[string]any
	if err := json.Unmarshal(got.Body.Bytes(), &gotBody); err != nil {
		t.Fatalf("%s: unmarshal got body: %v", label, err)
	}
	if err := json.Unmarshal(baseline.Body.Bytes(), &baseBody); err != nil {
		t.Fatalf("%s: unmarshal baseline body: %v", label, err)
	}
	for _, volatile := range []string{"requestId", "traceId"} {
		delete(gotBody, volatile)
		delete(baseBody, volatile)
	}
	errMsg, ok := gotBody["error"].(string)
	if !ok || errMsg == "" {
		t.Fatalf("%s: missing or non-string error field in %v", label, gotBody)
	}
	if !reflect.DeepEqual(gotBody, baseBody) {
		t.Errorf("%s: error payload differs (got=%v, baseline=%v): resource-existence leak", label, gotBody, baseBody)
	}
}

// assertTileForUser uses t.Errorf (never t.Fatalf) so it is safe to call from
// worker goroutines in TestBOLA_ConcurrentAlternatingIdentities.
func assertTileForUser(t *testing.T, router http.Handler, path, token, wantMarker, forbidMarker string) {
	t.Helper()
	w := serveAuthed(router, path, token)
	if w.Code != http.StatusOK {
		t.Errorf("%s (%s): status=%d, want 200", path, token, w.Code)
		return
	}
	assertCacheIsolationHeader(t, path+" ("+token+")", w)
	body := w.Body.String()
	if body != wantMarker || strings.Contains(body, forbidMarker) {
		t.Errorf("%s (%s): tile body = %q, want %q (forbid %q)", path, token, body, wantMarker, forbidMarker)
	}
}
