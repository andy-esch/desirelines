package activities_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/config"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/activities"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/server"
	"github.com/andy-esch/desirelines/packages/apigateway/middleware"
	"github.com/andy-esch/desirelines/packages/apigateway/pkg/cors"
	"github.com/andy-esch/desirelines/packages/apigateway/repository"
	"github.com/andy-esch/desirelines/packages/apigateway/types/generated"
	activitiesv1 "github.com/andy-esch/desirelines/packages/apigateway/types/generated/activitiesv1"
)

func varyHeaderHas(h http.Header, token string) bool {
	for _, line := range h.Values("Vary") {
		for part := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// twoIdentityTokenVerifier maps bearer tokens to distinct Firebase UIDs.
type twoIdentityTokenVerifier struct {
	tokens map[string]string
}

func (v *twoIdentityTokenVerifier) VerifyIDToken(_ context.Context, idToken string) (*auth.Token, error) {
	uid, ok := v.tokens[idToken]
	if !ok {
		return nil, errors.New("invalid token")
	}
	return &auth.Token{UID: uid}, nil
}

// mutableAccessChecker simulates the Firestore athlete allowlist with live revocation.
type mutableAccessChecker struct {
	mu      sync.RWMutex
	allowed map[string]bool
}

func (c *mutableAccessChecker) IsAllowed(_ context.Context, userID string) (bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.allowed[userID], nil
}

func (c *mutableAccessChecker) revoke(userID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.allowed, userID)
}

// perUserActivityRepo returns distinct, user-tagged payloads for every read method
// so cross-user cache leaks are immediately visible in response bodies.
type perUserActivityRepo struct{}

var _ repository.ActivityRepository = (*perUserActivityRepo)(nil)

func (r *perUserActivityRepo) Ping(context.Context) error { return nil }
func (r *perUserActivityRepo) Close() error               { return nil }
func (r *perUserActivityRepo) GetYearMetadata(_ context.Context, userID string, _ int) (*generated.YearMetadata, error) {
	return &generated.YearMetadata{
		Year:               2024,
		Sports:             []string{"Ride"},
		Totals:             map[string]*generated.SportTotals{"Ride": {Activities: 1, DistanceMeters: new(1000.0)}},
		AggregationVersion: "v-" + userID,
	}, nil
}
func (r *perUserActivityRepo) GetMultiSportMetrics(_ context.Context, userID string, _ int, _ []string, _ *time.Location) (map[string]*generated.SportMetrics, error) {
	return map[string]*generated.SportMetrics{
		"Ride": {Timeseries: []*generated.CumulativeMetricsEntry{{Date: userID + "-2024-01-01", Activities: new(int32(1))}}},
	}, nil
}
func (r *perUserActivityRepo) GetMultiSportMetricsByDateRange(ctx context.Context, userID, _, _ string, sports []string) (map[string]*generated.SportMetrics, error) {
	return r.GetMultiSportMetrics(ctx, userID, 0, sports, time.UTC)
}
func (r *perUserActivityRepo) GetMultiSportDailySummary(_ context.Context, userID string, _ int, _ []string, _ *time.Location) (map[string]*generated.DailySummary, error) {
	return map[string]*generated.DailySummary{
		"Ride": {Daily: map[string]*generated.DailyActivity{userID + "-2024-01-01": {Activities: 1}}},
	}, nil
}
func (r *perUserActivityRepo) GetMultiSportDailySummaryByDateRange(ctx context.Context, userID, _, _ string, sports []string) (map[string]*generated.DailySummary, error) {
	return r.GetMultiSportDailySummary(ctx, userID, 0, sports, time.UTC)
}
func (r *perUserActivityRepo) GetActivityByID(_ context.Context, userID string, id int64) (*activitiesv1.Activity, error) {
	return &activitiesv1.Activity{Id: id, Name: "activity-for-" + userID, Sport: "Ride"}, nil
}
func (r *perUserActivityRepo) ListActivities(_ context.Context, filter repository.ActivityListFilter) (*activitiesv1.ListActivitiesResponse, error) {
	return &activitiesv1.ListActivitiesResponse{
		Activities: []*activitiesv1.ActivitySummary{{Id: 1, Name: "list-for-" + filter.UserID, Sport: "Ride"}},
	}, nil
}
func (r *perUserActivityRepo) AggregateActivities(_ context.Context, _ repository.ActivityAggregateFilter) ([]*activitiesv1.ActivityBucket, error) {
	return nil, nil
}
func (r *perUserActivityRepo) GetMapTile(_ context.Context, userID string, _, _, _ int) ([]byte, error) {
	if userID == "alice" {
		return []byte("mvt-tile-for-alice"), nil
	}
	return []byte("mvt-tile-for-bob"), nil
}
func (r *perUserActivityRepo) GetMapRegionSummary(_ context.Context, userID string) ([]repository.RegionSummary, error) {
	return []repository.RegionSummary{{RegionID: 1, Name: "region-for-" + userID, Kind: "cbsa_metro", ActivityCount: 1}}, nil
}
func (r *perUserActivityRepo) GetMapDataset(_ context.Context, userID string) ([]*activitiesv1.MapActivity, error) {
	return []*activitiesv1.MapActivity{{ActivityId: 1, Name: "dataset-for-" + userID, Sport: "Ride"}}, nil
}

// rfc9111PrivateCache models a single browser's private HTTP cache (RFC 9111 §4.1):
// responses without `no-store` are stored under (method, URL) along with the request
// headers nominated by `Vary`. A later request matches the stored entry only if every
// `Vary`-nominated header has the same value. Without `Vary: Authorization`, user B's
// request on the same browser would falsely hit user A's cached entry.
type cachedEntry struct {
	body        []byte
	varyHeaders []string
	reqHeaders  http.Header
}

type rfc9111PrivateCache struct {
	entries map[string]cachedEntry
}

func newRFC9111PrivateCache() *rfc9111PrivateCache {
	return &rfc9111PrivateCache{entries: make(map[string]cachedEntry)}
}

func (c *rfc9111PrivateCache) lookup(req *http.Request) ([]byte, bool) {
	entry, ok := c.entries[req.Method+" "+req.URL.String()]
	if !ok {
		return nil, false
	}
	for _, hdr := range entry.varyHeaders {
		if hdr == "*" || req.Header.Get(hdr) != entry.reqHeaders.Get(hdr) {
			return nil, false
		}
	}
	return entry.body, true
}

func (c *rfc9111PrivateCache) store(req *http.Request, resp *httptest.ResponseRecorder) {
	cc := strings.ToLower(resp.Header().Get("Cache-Control"))
	if strings.Contains(cc, "no-store") || !strings.Contains(cc, "max-age=") {
		return
	}
	var vary []string
	for _, line := range resp.Header().Values("Vary") {
		for part := range strings.SplitSeq(line, ",") {
			if tok := strings.TrimSpace(part); tok != "" {
				vary = append(vary, tok)
			}
		}
	}
	c.entries[req.Method+" "+req.URL.String()] = cachedEntry{
		body:        append([]byte(nil), resp.Body.Bytes()...),
		varyHeaders: vary,
		reqHeaders:  req.Header.Clone(),
	}
}

func newTwoIdentityRouter(t *testing.T, access *mutableAccessChecker) http.Handler {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)

	corsHandler, err := cors.NewHandler([]string{"https://app.example.com"}, logger, false)
	if err != nil {
		t.Fatalf("cors.NewHandler: %v", err)
	}
	verifier := &twoIdentityTokenVerifier{
		tokens: map[string]string{
			"token-alice": "alice",
			"token-bob":   "bob",
		},
	}
	authMW, err := middleware.NewAuthMiddleware(verifier, access, logger, nil, nil, nil)
	if err != nil {
		t.Fatalf("NewAuthMiddleware: %v", err)
	}
	sportConfig, err := config.LoadSportConfig("")
	if err != nil {
		t.Fatalf("LoadSportConfig: %v", err)
	}
	h := activities.NewHandler(&perUserActivityRepo{}, sportConfig, logger)

	noop := func(http.ResponseWriter, *http.Request) {}
	return server.NewRouter(
		server.RouterConfig{CORSHandler: corsHandler, AuthMiddleware: authMW},
		server.PublicRoutes{
			Health: noop, Ready: noop, SportConfig: noop,
			AuthInitiate: noop, AuthInitiateStart: noop, AuthCallback: noop,
		},
		server.AuthenticatedRoutes{
			GetMetadata:        h.HandleMetadata,
			GetMetrics:         h.HandleMetrics,
			GetSource:          h.HandleSource,
			GetMapTile:         h.HandleMapTile,
			GetMapTileJSON:     h.HandleMapTileJSON,
			GetMapRegions:      h.HandleMapRegions,
			GetMapDataset:      h.HandleMapDataset,
			ListActivities:     h.HandleListActivities,
			GetActivitySummary: h.HandleActivitySummary,
			GetActivityByID:    h.HandleGetActivity,
		},
		logger,
	)
}

func authedCORSRequest(path, token string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

func TestTwoIdentityCacheIsolation(t *testing.T) {
	pastYear := time.Now().Year() - 1
	access := &mutableAccessChecker{allowed: map[string]bool{"alice": true, "bob": true}}
	router := newTwoIdentityRouter(t, access)

	const (
		wantPastCacheControl = "private, max-age=3600"
		wantMapCacheControl  = "private, max-age=300, must-revalidate"
	)

	cacheableRoutes := []struct {
		name             string
		path             string
		wantCacheControl string
		userSpecific     bool
	}{
		{"past-year metadata", fmt.Sprintf("/v1/activities/%d/metadata", pastYear), wantPastCacheControl, true},
		{"past-year metrics", fmt.Sprintf("/v1/activities/%d/metrics?sport=cycling", pastYear), wantPastCacheControl, true},
		{"past-year source", fmt.Sprintf("/v1/activities/%d/source?sport=cycling", pastYear), wantPastCacheControl, true},
		{"map tile", "/v1/activities/map/tiles/10/301/384", wantMapCacheControl, true},
		{"map regions", "/v1/activities/map/regions", wantMapCacheControl, true},
		{"map dataset", "/v1/activities/map/dataset", wantMapCacheControl, true},
		{"map tilejson", "/v1/activities/map/tiles.json", wantMapCacheControl, false},
	}

	for _, tc := range cacheableRoutes {
		t.Run(tc.name, func(t *testing.T) {
			cache := newRFC9111PrivateCache()

			// 1. Alice fetches and populates the single-browser private cache.
			reqAlice := authedCORSRequest(tc.path, "token-alice")
			wAlice := httptest.NewRecorder()
			router.ServeHTTP(wAlice, reqAlice)
			if wAlice.Code != http.StatusOK {
				t.Fatalf("alice status = %d, want 200 (body=%s)", wAlice.Code, wAlice.Body.String())
			}
			if got := wAlice.Header().Get("Cache-Control"); got != tc.wantCacheControl {
				t.Errorf("Cache-Control = %q, want %q", got, tc.wantCacheControl)
			}
			if !varyHeaderHas(wAlice.Header(), "Authorization") {
				t.Errorf("Vary = %v, want Authorization included", wAlice.Header().Values("Vary"))
			}
			if !varyHeaderHas(wAlice.Header(), "Origin") {
				t.Errorf("Vary = %v, want CORS Origin preserved alongside Authorization", wAlice.Header().Values("Vary"))
			}
			if tc.userSpecific && !strings.Contains(wAlice.Body.String(), "alice") {
				t.Fatalf("alice body missing user marker: %s", wAlice.Body.String())
			}
			cache.store(reqAlice, wAlice)

			// 2. Same user (Alice) hits the private cache.
			if _, hit := cache.lookup(authedCORSRequest(tc.path, "token-alice")); !hit {
				t.Error("expected cache hit for same Authorization token")
			}

			// 3. Different user (Bob) on the same browser MUST miss the cache and get Bob's data.
			reqBob := authedCORSRequest(tc.path, "token-bob")
			if cachedBody, hit := cache.lookup(reqBob); hit {
				t.Fatalf("cross-user cache leak: bob hit alice's cached response (%q)", string(cachedBody))
			}
			wBob := httptest.NewRecorder()
			router.ServeHTTP(wBob, reqBob)
			if wBob.Code != http.StatusOK {
				t.Fatalf("bob status = %d, want 200", wBob.Code)
			}
			if tc.userSpecific {
				if !strings.Contains(wBob.Body.String(), "bob") || strings.Contains(wBob.Body.String(), "alice") {
					t.Errorf("bob body leaked or wrong user: %s", wBob.Body.String())
				}
			}
		})
	}
}

func TestTwoIdentityCacheIsolation_CurrentYearAndRevokedStayNoStore(t *testing.T) {
	currentYear := time.Now().Year()
	pastYear := currentYear - 1
	access := &mutableAccessChecker{allowed: map[string]bool{"alice": true, "bob": true}}
	router := newTwoIdentityRouter(t, access)

	// Current-year endpoints must stay no-store (not privately cached).
	for _, path := range []string{
		fmt.Sprintf("/v1/activities/%d/metadata", currentYear),
		fmt.Sprintf("/v1/activities/%d/metrics?sport=cycling", currentYear),
		fmt.Sprintf("/v1/activities/%d/source?sport=cycling", currentYear),
		"/v1/activities/summary",
		"/v1/activities",
		"/v1/activities/42",
	} {
		t.Run("no-store "+path, func(t *testing.T) {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, authedCORSRequest(path, "token-alice"))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", w.Code)
			}
			if got := w.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
		})
	}

	// Revoking Alice immediately denies reads with 403 + Cache-Control: no-store,
	// while Bob continues reading normally.
	access.revoke("alice")
	for _, path := range []string{
		fmt.Sprintf("/v1/activities/%d/metadata", pastYear),
		"/v1/activities/map/dataset",
	} {
		t.Run("revoked "+path, func(t *testing.T) {
			wAlice := httptest.NewRecorder()
			router.ServeHTTP(wAlice, authedCORSRequest(path, "token-alice"))
			if wAlice.Code != http.StatusForbidden {
				t.Errorf("revoked alice status = %d, want 403", wAlice.Code)
			}
			if got := wAlice.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("revoked alice Cache-Control = %q, want no-store", got)
			}

			wBob := httptest.NewRecorder()
			router.ServeHTTP(wBob, authedCORSRequest(path, "token-bob"))
			if wBob.Code != http.StatusOK {
				t.Errorf("allowlisted bob status = %d, want 200", wBob.Code)
			}
		})
	}
}
