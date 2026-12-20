package activities

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/config"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/testutil"
	"github.com/andy-esch/desirelines/packages/apigateway/middleware"
	"github.com/andy-esch/desirelines/packages/apigateway/repository"
	activitiesv1 "github.com/andy-esch/desirelines/packages/apigateway/types/generated/activitiesv1"
	"github.com/go-chi/chi/v5"
)

func newTestHandler(t *testing.T) *Handler {
	t.Helper()
	return newTestHandlerWithRepo(t, &testutil.ActivityRepository{})
}

func newTestHandlerWithRepo(t *testing.T, repo *testutil.ActivityRepository) *Handler {
	t.Helper()
	sportConfig, err := config.LoadSportConfig("")
	if err != nil {
		t.Fatalf("failed to load sport config: %v", err)
	}
	return NewHandler(repo, sportConfig, slog.Default())
}

func TestDecodeCursor(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		wantTimestamp string
		wantID        int64
		wantErr       bool
	}{
		{
			name:          "valid cursor",
			input:         base64.URLEncoding.EncodeToString([]byte("2025-12-28T08:30:00Z|12345678901")),
			wantTimestamp: "2025-12-28T08:30:00Z",
			wantID:        12345678901,
			wantErr:       false,
		},
		{
			name:          "valid cursor with full RFC3339 timestamp",
			input:         base64.URLEncoding.EncodeToString([]byte("2025-01-01T12:00:00Z|999")),
			wantTimestamp: "2025-01-01T12:00:00Z",
			wantID:        999,
			wantErr:       false,
		},
		{
			// ListActivities keeps sub-second precision in its cursors; the longest one
			// (microseconds, the largest ID) still fits the 64-byte decoded cap.
			name:          "valid cursor with microseconds and the largest ID",
			input:         base64.URLEncoding.EncodeToString([]byte("2025-12-28T08:30:00.123456Z|9223372036854775807")),
			wantTimestamp: "2025-12-28T08:30:00.123456Z",
			wantID:        9223372036854775807,
			wantErr:       false,
		},
		{
			name:    "invalid base64",
			input:   "not-valid-base64!!!",
			wantErr: true,
		},
		{
			name:    "valid base64 but missing pipe",
			input:   base64.URLEncoding.EncodeToString([]byte("no-pipe-separator")),
			wantErr: true,
		},
		{
			name:    "valid base64 but non-numeric ID",
			input:   base64.URLEncoding.EncodeToString([]byte("2025-01-01|not-a-number")),
			wantErr: true,
		},
		{
			name:    "valid base64 but invalid timestamp format",
			input:   base64.URLEncoding.EncodeToString([]byte("not-a-timestamp|123")),
			wantErr: true,
		},
		{
			name:    "empty string",
			input:   "",
			wantErr: true,
		},
		{
			name:    "pipe only (empty timestamp)",
			input:   base64.URLEncoding.EncodeToString([]byte("|123")),
			wantErr: true,
		},
		{
			name:    "zero ID rejected",
			input:   base64.URLEncoding.EncodeToString([]byte("2025-01-01T12:00:00Z|0")),
			wantErr: true,
		},
		{
			name:    "negative ID rejected",
			input:   base64.URLEncoding.EncodeToString([]byte("2025-01-01T12:00:00Z|-5")),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := decodeCursor(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("decodeCursor() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err == nil {
				if got.Timestamp != tt.wantTimestamp {
					t.Errorf("decodeCursor() timestamp = %v, want %v", got.Timestamp, tt.wantTimestamp)
				}
				if got.ID != tt.wantID {
					t.Errorf("decodeCursor() ID = %v, want %v", got.ID, tt.wantID)
				}
			}
		})
	}
}

// TestDecodeCursor_RejectsOversizedDecodedPayload verifies that decodeCursor
// enforces the maxCursorDecodedLength bound on the *decoded* payload, even
// when the base64 input fits within validate.MaxCursorLength (100 bytes).
// 80 bytes of "x" base64-encodes to ~108 chars (over MaxCursorLength), so we
// pick a payload that decodes to 80 bytes to ensure the bound is the decoded
// cap, not the input cap.
func TestDecodeCursor_RejectsOversizedDecodedPayload(t *testing.T) {
	// 80 bytes of "x" — over maxCursorDecodedLength (64) once decoded.
	payload := strings.Repeat("x", 80)
	encoded := base64.URLEncoding.EncodeToString([]byte(payload))
	_, err := decodeCursor(encoded)
	if err == nil {
		t.Fatal("expected error for oversized decoded payload, got nil")
	}
	if !strings.Contains(err.Error(), "too long") {
		t.Errorf("expected 'too long' error, got: %v", err)
	}
}

func TestHandler_validateAndGetYear(t *testing.T) {
	handler := newTestHandler(t)

	tests := []struct {
		name      string
		yearParam string
		wantOK    bool
		wantYear  int
	}{
		{"valid year 2024", "2024", true, 2024},
		{"valid year 2000", "2000", true, 2000},
		{"valid year 2050", "2050", true, 2050},
		{"invalid year 1999", "1999", false, 0},
		{"invalid year 2051", "2051", false, 0},
		{"invalid format abc", "abc", false, 0},
		{"invalid format 20", "20", false, 0},
		{"empty", "", false, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create request with chi URL param
			req := httptest.NewRequest(http.MethodGet, "/activities/"+tt.yearParam+"/metadata", nil)
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("year", tt.yearParam)
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

			w := httptest.NewRecorder()

			gotYear, gotOK := handler.validateAndGetYear(w, req)
			if gotOK != tt.wantOK {
				t.Errorf("validateAndGetYear() ok = %v, want %v", gotOK, tt.wantOK)
			}
			if gotOK && gotYear != tt.wantYear {
				t.Errorf("validateAndGetYear() year = %v, want %v", gotYear, tt.wantYear)
			}
			if !gotOK && w.Code != http.StatusBadRequest {
				t.Errorf("validateAndGetYear() status = %v, want %v", w.Code, http.StatusBadRequest)
			}
		})
	}
}

func TestHandler_validateAndGetSportTypes(t *testing.T) {
	handler := newTestHandler(t)

	tests := []struct {
		name       string
		sportParam string
		wantOK     bool
		wantTypes  []string // nil means we don't check types, just that it succeeded
	}{
		{"valid cycling", "cycling", true, nil},
		{"valid running", "running", true, nil},
		{"valid yoga", "yoga", true, nil},
		{"invalid sport", "badminton", false, nil},
		{"empty sport", "", false, nil},
		{"case sensitive", "Cycling", false, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := "/activities/2024/metrics"
			if tt.sportParam != "" {
				url += "?sport=" + tt.sportParam
			}
			req := httptest.NewRequest(http.MethodGet, url, nil)
			w := httptest.NewRecorder()

			gotTypes, gotOK := handler.validateAndGetSportTypes(w, req)
			if gotOK != tt.wantOK {
				t.Errorf("validateAndGetSportTypes() ok = %v, want %v", gotOK, tt.wantOK)
			}
			if gotOK && len(gotTypes) == 0 {
				t.Error("validateAndGetSportTypes() returned empty types for valid sport")
			}
			if !gotOK && w.Code != http.StatusBadRequest {
				t.Errorf("validateAndGetSportTypes() status = %v, want %v", w.Code, http.StatusBadRequest)
			}
		})
	}
}

func TestIsMultiSportRequest(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want bool
	}{
		{"sports param present", "/activities/2024/metrics?sports=cycling,running", true},
		{"sport param only", "/activities/2024/metrics?sport=cycling", false},
		{"both params", "/activities/2024/metrics?sport=cycling&sports=cycling,running", true},
		{"no sport params", "/activities/2024/metrics", false},
		{"empty sports param", "/activities/2024/metrics?sports=", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.url, nil)
			got := isMultiSportRequest(req)
			if got != tt.want {
				t.Errorf("isMultiSportRequest() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHandler_validateMultiSportQuery(t *testing.T) {
	handler := newTestHandler(t)

	tests := []struct {
		name       string
		url        string
		yearParam  string
		wantNil    bool
		wantStatus int // only checked when wantNil is true
		wantSports int // number of sport categories expected
	}{
		{
			name:       "valid single sport",
			url:        "/activities/2024/metrics?sports=cycling",
			yearParam:  "2024",
			wantNil:    false,
			wantSports: 1,
		},
		{
			name:       "valid multiple sports",
			url:        "/activities/2024/metrics?sports=cycling,running,yoga",
			yearParam:  "2024",
			wantNil:    false,
			wantSports: 3,
		},
		{
			name:       "valid with date range",
			url:        "/activities/2024/metrics?sports=cycling,running&from=2024-01-01&to=2024-06-30",
			yearParam:  "2024",
			wantNil:    false,
			wantSports: 2,
		},
		{
			name:       "missing sports param",
			url:        "/activities/2024/metrics",
			yearParam:  "2024",
			wantNil:    true,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid sport in list",
			url:        "/activities/2024/metrics?sports=cycling,badminton",
			yearParam:  "2024",
			wantNil:    true,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "empty sports value",
			url:        "/activities/2024/metrics?sports=",
			yearParam:  "2024",
			wantNil:    true,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "deduplicates sports",
			url:        "/activities/2024/metrics?sports=cycling,cycling",
			yearParam:  "2024",
			wantNil:    false,
			wantSports: 1, // map deduplicates
		},
		{
			name:       "trims whitespace",
			url:        "/activities/2024/metrics?sports=cycling,%20running",
			yearParam:  "2024",
			wantNil:    false,
			wantSports: 2, // TrimSpace makes " running" valid
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.url, nil)
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("year", tt.yearParam)
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

			w := httptest.NewRecorder()

			result := handler.validateMultiSportQuery(w, req)
			if tt.wantNil {
				if result != nil {
					t.Error("validateMultiSportQuery() should return nil")
				}
				if w.Code != tt.wantStatus {
					t.Errorf("validateMultiSportQuery() status = %v, want %v", w.Code, tt.wantStatus)
				}
			} else {
				if result == nil {
					t.Fatal("validateMultiSportQuery() returned nil unexpectedly")
					return
				}
				if len(result.sportCategories) != tt.wantSports {
					t.Errorf("validateMultiSportQuery() got %d categories, want %d", len(result.sportCategories), tt.wantSports)
				}
				// Verify each category has strava types
				for cat, types := range result.sportCategories {
					if len(types) == 0 {
						t.Errorf("category %q has no strava types", cat)
					}
				}
			}
		})
	}
}

// Test that the Handler struct implements expected constructor pattern
func TestNewHandler(t *testing.T) {
	sportConfig, err := config.LoadSportConfig("")
	if err != nil {
		t.Fatalf("failed to load sport config: %v", err)
	}

	handler := NewHandler(&testutil.ActivityRepository{}, sportConfig, slog.Default())

	if handler == nil {
		t.Fatal("NewHandler returned nil")
		return
	}
	if handler.repo == nil {
		t.Error("Handler.repo is nil")
	}
	if handler.sportConfig == nil {
		t.Error("Handler.sportConfig is nil")
	}
	if handler.logger == nil {
		t.Error("Handler.logger is nil")
	}
}

func TestHandleMapTile(t *testing.T) {
	tests := []struct {
		name       string
		z, x, y    string
		userID     string
		mock       *testutil.ActivityRepository
		wantStatus int
	}{
		{"happy path", "10", "301", "384", "user-123", &testutil.ActivityRepository{MapTile: []byte("mvt-bytes")}, http.StatusOK},
		{"empty tile is still 200", "10", "301", "384", "user-123", &testutil.ActivityRepository{MapTile: []byte{}}, http.StatusOK},
		{"invalid z", "abc", "1", "1", "user-123", &testutil.ActivityRepository{}, http.StatusBadRequest},
		{"zoom too high", "23", "1", "1", "user-123", &testutil.ActivityRepository{}, http.StatusBadRequest},
		{"x out of range for zoom", "1", "5", "0", "user-123", &testutil.ActivityRepository{}, http.StatusBadRequest},
		{"missing user ID", "10", "1", "1", "", &testutil.ActivityRepository{}, http.StatusInternalServerError},
		{"database error", "10", "1", "1", "user-123", &testutil.ActivityRepository{Err: errors.New("connection refused")}, http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestHandlerWithRepo(t, tt.mock)
			req := httptest.NewRequest(http.MethodGet,
				fmt.Sprintf("/activities/map/tiles/%s/%s/%s", tt.z, tt.x, tt.y), nil)

			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("z", tt.z)
			rctx.URLParams.Add("x", tt.x)
			rctx.URLParams.Add("y", tt.y)
			ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
			if tt.userID != "" {
				ctx = middleware.WithUserID(ctx, tt.userID)
			}
			req = req.WithContext(ctx)

			w := httptest.NewRecorder()
			handler.HandleMapTile(w, req)

			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if tt.wantStatus == http.StatusOK {
				if ct := w.Header().Get("Content-Type"); ct != mvtContentType {
					t.Errorf("Content-Type = %q, want %q", ct, mvtContentType)
				}
				assertPrivateVaryAuth(t, w.Header(), mapCacheControl)
				if !bytes.Equal(w.Body.Bytes(), tt.mock.MapTile) {
					t.Errorf("body = %q, want %q", w.Body.Bytes(), tt.mock.MapTile)
				}
			} else if got := w.Header().Get("Cache-Control"); got != "" {
				t.Errorf("unexpected Cache-Control %q on status %d", got, w.Code)
			}
		})
	}
}

func TestHandleMapRegions(t *testing.T) {
	sample := []repository.RegionSummary{
		{RegionID: 1, Name: "Boston-Cambridge-Newton, MA-NH", Kind: "cbsa_metro",
			ActivityCount: 5, BBox: [4]float64{-71.2, 42.2, -70.9, 42.5}},
	}

	tests := []struct {
		name       string
		userID     string
		mock       *testutil.ActivityRepository
		wantStatus int
		wantLen    int // -1 to skip body check
	}{
		{"happy path", "user-123", &testutil.ActivityRepository{MapRegionSummary: sample}, http.StatusOK, 1},
		{"empty results", "user-123", &testutil.ActivityRepository{MapRegionSummary: []repository.RegionSummary{}}, http.StatusOK, 0},
		{"missing user ID", "", &testutil.ActivityRepository{}, http.StatusInternalServerError, -1},
		{"database error", "user-123", &testutil.ActivityRepository{Err: errors.New("connection refused")}, http.StatusInternalServerError, -1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestHandlerWithRepo(t, tt.mock)
			req := httptest.NewRequest(http.MethodGet, "/activities/map/regions", nil)
			if tt.userID != "" {
				req = req.WithContext(middleware.WithUserID(req.Context(), tt.userID))
			}

			w := httptest.NewRecorder()
			handler.HandleMapRegions(w, req)

			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if tt.wantLen >= 0 {
				assertPrivateVaryAuth(t, w.Header(), mapCacheControl)
				var resp repository.RegionsResponse
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal response: %v", err)
				}
				if len(resp.Regions) != tt.wantLen {
					t.Errorf("regions len = %d, want %d", len(resp.Regions), tt.wantLen)
				}
			}
		})
	}
}

func TestHandleMapTileJSON(t *testing.T) {
	handler := newTestHandler(t)

	t.Run("returns a valid TileJSON doc sourced from the shared zoom constants", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/activities/map/tiles.json", nil)
		req = req.WithContext(middleware.WithUserID(req.Context(), "user-123"))
		w := httptest.NewRecorder()

		handler.HandleMapTileJSON(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		assertPrivateVaryAuth(t, w.Header(), mapCacheControl)
		assertValidTileJSON(t, w.Body.Bytes())
	})

	t.Run("requires an authenticated user", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/activities/map/tiles.json", nil)
		w := httptest.NewRecorder()
		handler.HandleMapTileJSON(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 (missing user)", w.Code)
		}
	})
}

// assertValidTileJSON checks the body is a TileJSON 3.0.0 doc whose zoom levels + LOD
// split come from the shared repository.Tile*Zoom constants, with a path-relative tile
// template (correct behind the /api StripPrefix, no Host-header reflection).
func assertValidTileJSON(t *testing.T, body []byte) {
	t.Helper()
	var doc struct {
		TileJSON     string   `json:"tilejson"`
		Tiles        []string `json:"tiles"`
		MinZoom      int      `json:"minzoom"`
		MaxZoom      int      `json:"maxzoom"`
		VectorLayers []struct {
			ID      string `json:"id"`
			MinZoom int    `json:"minzoom"`
			MaxZoom int    `json:"maxzoom"`
		} `json:"vector_layers"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc.TileJSON != "3.0.0" {
		t.Errorf("tilejson = %q, want 3.0.0", doc.TileJSON)
	}
	if len(doc.Tiles) != 1 {
		t.Fatalf("tiles = %v, want exactly one template", doc.Tiles)
	}
	if !strings.Contains(doc.Tiles[0], "{z}/{x}/{y}") {
		t.Errorf("tiles[0] = %q, want a {z}/{x}/{y} template", doc.Tiles[0])
	}
	// Path-relative (no scheme/host): an absolute URL built from the request would be
	// wrong behind the /api StripPrefix and would echo an untrusted Host header.
	if strings.Contains(doc.Tiles[0], "://") || strings.HasPrefix(doc.Tiles[0], "/") {
		t.Errorf("tiles[0] = %q, want a path-relative template", doc.Tiles[0])
	}
	if doc.MinZoom != repository.TileMinZoom || doc.MaxZoom != repository.TileMaxZoom {
		t.Errorf("zoom = %d..%d, want %d..%d",
			doc.MinZoom, doc.MaxZoom, repository.TileMinZoom, repository.TileMaxZoom)
	}
	// LOD split: `routes` lines start at lineMinZoom; `route_points` dots stop just
	// below it, abutting with no gap/overlap.
	routesMinZoom, pointsMaxZoom := -1, -1
	for _, vl := range doc.VectorLayers {
		switch vl.ID {
		case "routes":
			routesMinZoom = vl.MinZoom
		case "route_points":
			pointsMaxZoom = vl.MaxZoom
		}
	}
	if routesMinZoom != repository.TileLineMinZoom {
		t.Errorf("routes layer minzoom = %d, want %d (lineMinZoom)", routesMinZoom, repository.TileLineMinZoom)
	}
	if pointsMaxZoom != repository.TileLineMinZoom-1 {
		t.Errorf("route_points maxzoom = %d, want %d (lineMinZoom-1)", pointsMaxZoom, repository.TileLineMinZoom-1)
	}
}

func TestHandleMapDataset(t *testing.T) {
	sample := []*activitiesv1.MapActivity{
		{
			ActivityId:     1,
			Name:           "Morning Ride",
			Sport:          "Ride",
			DistanceMeters: 1000,
			MovingTime:     100,
			StartDateLocal: "2024-01-15T08:00:00Z",
			RegionIds:      []int64{7, 9},
			Bbox:           []float64{-71.2, 42.2, -70.9, 42.5},
		},
	}

	tests := []struct {
		name       string
		userID     string
		mock       *testutil.ActivityRepository
		wantStatus int
		wantLen    int // -1 to skip body check
	}{
		{"happy path", "user-123", &testutil.ActivityRepository{MapDataset: sample}, http.StatusOK, 1},
		{"empty results", "user-123", &testutil.ActivityRepository{MapDataset: []*activitiesv1.MapActivity{}}, http.StatusOK, 0},
		{"missing user ID", "", &testutil.ActivityRepository{}, http.StatusInternalServerError, -1},
		{"database error", "user-123", &testutil.ActivityRepository{Err: errors.New("connection refused")}, http.StatusInternalServerError, -1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestHandlerWithRepo(t, tt.mock)
			req := httptest.NewRequest(http.MethodGet, "/activities/map/dataset", nil)
			if tt.userID != "" {
				req = req.WithContext(middleware.WithUserID(req.Context(), tt.userID))
			}

			w := httptest.NewRecorder()
			handler.HandleMapDataset(w, req)

			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if tt.wantLen < 0 {
				return
			}
			assertPrivateVaryAuth(t, w.Header(), mapCacheControl)
			// Body is protojson (camelCase keys), not the snake_case proto names.
			var resp struct {
				Activities []map[string]any `json:"activities"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			if len(resp.Activities) != tt.wantLen {
				t.Fatalf("activities len = %d, want %d", len(resp.Activities), tt.wantLen)
			}
			if tt.wantLen == 0 {
				return
			}
			assertSampleMapActivity(t, resp.Activities[0])
		})
	}
}

// assertSampleMapActivity checks the protojson body of the sample MapActivity:
// the sport is mapped to a category, camelCase keys survive, and name + region
// tags serialize. Extracted from TestHandleMapDataset to keep its complexity low.
func assertSampleMapActivity(t *testing.T, a map[string]any) {
	t.Helper()
	// Sport must be mapped from the raw Strava type "Ride" to a category.
	sport, ok := a["sport"].(string)
	if !ok {
		t.Fatal("sport field missing or not a string")
	}
	if sport == "Ride" || sport == "" {
		t.Errorf("sport should be mapped to a category, got %q", sport)
	}
	name, hasName := a["name"].(string)
	if !hasName || name != "Morning Ride" {
		t.Errorf("name = %q, want %q", name, "Morning Ride")
	}

	// CONTRACT: protojson serializes proto int64 as JSON *strings* (not numbers),
	// to avoid JS precision loss. The web client must parse `activityId` /
	// `regionIds` back to numbers (see packages/web/src/api/map.ts fetchMapDataset)
	// so they match the MVT tile's numeric `activity_id` in the map cross-filter.
	// Pin that here: if a future change makes these numbers, the frontend coercion
	// (and a downstream cross-filter) silently breaks — this test should catch it.
	if _, isString := a["activityId"].(string); !isString {
		t.Errorf("activityId must serialize as a JSON string (protojson int64), got %T", a["activityId"])
	}
	ids, isSlice := a["regionIds"].([]any)
	if !isSlice || len(ids) != 2 {
		t.Fatalf("regionIds = %v, want 2 ids", a["regionIds"])
	}
	if _, isString := ids[0].(string); !isString {
		t.Errorf("regionIds elements must serialize as JSON strings (protojson int64), got %T", ids[0])
	}
}

func TestPickDefaultViewport(t *testing.T) {
	metro := repository.RegionSummary{RegionID: 1, Kind: "cbsa_metro", ActivityCount: 3}
	county := repository.RegionSummary{RegionID: 2, Kind: "county", ActivityCount: 50}
	micro := repository.RegionSummary{RegionID: 3, Kind: "cbsa_micro", ActivityCount: 5}
	earth := repository.RegionSummary{RegionID: 4, Kind: "global", ActivityCount: 99}

	tests := []struct {
		name    string
		regions []repository.RegionSummary // ordered by count desc, as the SQL returns
		wantID  int64                      // -1 means nil
	}{
		{"metro beats higher-count county", []repository.RegionSummary{earth, county, micro, metro}, 1},
		{"micro when no metro", []repository.RegionSummary{earth, county, micro}, 3},
		{"county when no cbsa", []repository.RegionSummary{earth, county}, 2},
		{"earth as last resort", []repository.RegionSummary{earth}, 4},
		{"nil when empty", nil, -1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pickDefaultViewport(tt.regions)
			if tt.wantID == -1 {
				if got != nil {
					t.Fatalf("want nil, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("want region %d, got nil", tt.wantID)
			}
			if got.RegionID != tt.wantID {
				t.Errorf("viewport = region %d (%s), want %d", got.RegionID, got.Kind, tt.wantID)
			}
		})
	}
}

func TestHandleGetActivity(t *testing.T) {
	// HandleGetActivity is the GET /activities/{id} endpoint. Coverage was at
	// 0% before this test — adding even one happy-path test pins down the
	// basic contract (parse id, query repo, map sport, respond 200) and
	// covers the otel.AddChiURLParamsAs call site that stamps
	// `desirelines.activity_id` on the active span.
	tests := []struct {
		name       string
		idParam    string
		mock       *testutil.ActivityRepository
		wantStatus int
	}{
		{
			name:    "happy path returns 200",
			idParam: "12345",
			mock: &testutil.ActivityRepository{
				Activity: &activitiesv1.Activity{Id: 12345, Sport: "Ride"},
			},
			wantStatus: http.StatusOK,
		},
		{
			name:       "invalid id format returns 400",
			idParam:    "not-a-number",
			mock:       &testutil.ActivityRepository{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "negative id returns 400",
			idParam:    "-1",
			mock:       &testutil.ActivityRepository{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "repository error returns 500",
			idParam:    "12345",
			mock:       &testutil.ActivityRepository{Err: errors.New("db down")},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:       "missing activity returns 404",
			idParam:    "12345",
			mock:       &testutil.ActivityRepository{Activity: nil},
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestHandlerWithRepo(t, tt.mock)

			req := httptest.NewRequest(http.MethodGet, "/activities/"+tt.idParam, nil)
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", tt.idParam)
			ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
			ctx = middleware.WithUserID(ctx, "user-123")
			req = req.WithContext(ctx)

			w := httptest.NewRecorder()
			handler.HandleGetActivity(w, req)

			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d (body: %s)", w.Code, tt.wantStatus, w.Body.String())
			}
		})
	}
}

// varyContains reports whether header's Vary values include token (case-insensitive,
// handling both multiple Vary header lines and comma-separated lists per RFC 9110).
func varyContains(h http.Header, token string) bool {
	for _, line := range h.Values("Vary") {
		for part := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func assertPrivateVaryAuth(t *testing.T, h http.Header, wantCacheControl string) {
	t.Helper()
	if got := h.Get("Cache-Control"); got != wantCacheControl {
		t.Errorf("Cache-Control = %q, want %q", got, wantCacheControl)
	}
	if !varyContains(h, "Authorization") {
		t.Errorf("Vary = %v, want Authorization included", h.Values("Vary"))
	}
}

func TestSetCachePastData(t *testing.T) {
	currentYear := time.Now().Year()
	pastYear := currentYear - 1

	t.Run("past year sets private Cache-Control and Vary: Authorization", func(t *testing.T) {
		w := httptest.NewRecorder()
		w.Header().Add("Vary", "Origin")

		setCachePastData(w, pastYear, "", false)

		assertPrivateVaryAuth(t, w.Header(), pastDataCacheControl)
		if !varyContains(w.Header(), "Origin") {
			t.Errorf("Vary = %v, want existing Origin preserved", w.Header().Values("Vary"))
		}
	})

	t.Run("past date range sets private Cache-Control and Vary: Authorization", func(t *testing.T) {
		w := httptest.NewRecorder()
		setCachePastData(w, 0, fmt.Sprintf("%d-12-31", pastYear), true)
		assertPrivateVaryAuth(t, w.Header(), pastDataCacheControl)
	})

	t.Run("current year leaves headers untouched so no-store stays in effect", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			year         int
			to           string
			useDateRange bool
		}{
			{"year param", currentYear, "", false},
			{"date range", 0, fmt.Sprintf("%d-06-30", currentYear), true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				setCachePastData(w, tc.year, tc.to, tc.useDateRange)
				if got := w.Header().Get("Cache-Control"); got != "" {
					t.Errorf("Cache-Control = %q, want empty", got)
				}
				if got := w.Header().Values("Vary"); len(got) != 0 {
					t.Errorf("Vary = %v, want empty", got)
				}
			})
		}
	})
}
