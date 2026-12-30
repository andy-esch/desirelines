package health

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/shared/gcplog"
)

// mockPinger is a minimal mock that only implements the Pinger interface.
// This demonstrates the benefit of Interface Segregation - tests only need
// to implement what the handler actually uses.
type mockPinger struct {
	pingErr error
}

func (m *mockPinger) Ping(ctx context.Context) error {
	return m.pingErr
}

// failingPinger fails the test if Ping is invoked. Used to assert that
// HandleLive never touches the database — the cost-protection invariant
// the entire split exists for.
type failingPinger struct {
	t *testing.T
}

func (p *failingPinger) Ping(ctx context.Context) error {
	p.t.Helper()
	p.t.Fatal("HandleLive must not call Pinger.Ping (regression: liveness should not touch DB)")
	return nil
}

// countingPinger records call counts. Useful when we want to assert ordering
// or counts without failing immediately.
type countingPinger struct {
	calls   atomic.Int64
	pingErr error
}

func (p *countingPinger) Ping(ctx context.Context) error {
	p.calls.Add(1)
	return p.pingErr
}

// sequencePinger returns a different error per call, indexed by call count
// (zero-based). Out-of-range calls return the last entry. Used for retry
// tests where attempt #1 and #2 should produce different outcomes.
type sequencePinger struct {
	calls atomic.Int64
	errs  []error
}

func (p *sequencePinger) Ping(ctx context.Context) error {
	idx := int(p.calls.Add(1) - 1)
	if idx >= len(p.errs) {
		idx = len(p.errs) - 1
	}
	return p.errs[idx]
}

func TestHandleLive(t *testing.T) {
	logger := gcplog.NewNoOpLogger()

	t.Run("returns 200 with healthy status", func(t *testing.T) {
		// Use failingPinger so the test fails immediately if HandleLive
		// regresses and starts calling Ping.
		h := NewHandler(&failingPinger{t: t}, logger)

		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		w := httptest.NewRecorder()

		h.HandleLive(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
		}

		var got Response
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}

		want := Response{Status: StatusHealthy}
		if got != want {
			t.Errorf("response = %+v, want %+v", got, want)
		}
	})

	t.Run("does not call Pinger.Ping (counted)", func(t *testing.T) {
		// Belt-and-suspenders: also use a counting pinger to make the
		// invariant explicit in the test name and assertion.
		pinger := &countingPinger{}
		h := NewHandler(pinger, logger)

		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		w := httptest.NewRecorder()

		h.HandleLive(w, req)

		if got := pinger.calls.Load(); got != 0 {
			t.Errorf("Pinger.Ping was called %d times; HandleLive must never call it", got)
		}
		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
		}
	})

	t.Run("omits database field from JSON", func(t *testing.T) {
		h := NewHandler(&failingPinger{t: t}, logger)

		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		w := httptest.NewRecorder()

		h.HandleLive(w, req)

		body := w.Body.String()
		if strings.Contains(body, "database") {
			t.Errorf("HandleLive JSON should not contain 'database' key, got: %s", body)
		}
		if !strings.Contains(body, `"status":"healthy"`) {
			t.Errorf("HandleLive JSON should contain status:healthy, got: %s", body)
		}
	})

	t.Run("Content-Type is application/json", func(t *testing.T) {
		h := NewHandler(&failingPinger{t: t}, logger)

		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		w := httptest.NewRecorder()

		h.HandleLive(w, req)

		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want %q", ct, "application/json")
		}
	})
}

func TestHandleReady(t *testing.T) {
	logger := gcplog.NewNoOpLogger()

	tests := []struct {
		name           string
		pinger         Pinger
		expectedStatus int
		expectedBody   Response
	}{
		{
			name:           "healthy database",
			pinger:         &mockPinger{pingErr: nil},
			expectedStatus: http.StatusOK,
			expectedBody: Response{
				Status:   StatusHealthy,
				Database: StatusHealthy,
			},
		},
		{
			name:           "unhealthy database",
			pinger:         &mockPinger{pingErr: errors.New("connection refused")},
			expectedStatus: http.StatusServiceUnavailable,
			expectedBody: Response{
				Status:   StatusUnhealthy,
				Database: StatusUnhealthy,
			},
		},
		{
			name:           "nil pinger (no database configured)",
			pinger:         nil,
			expectedStatus: http.StatusOK,
			expectedBody: Response{
				Status:   StatusHealthy,
				Database: "", // Empty string; omitempty ensures this is omitted from JSON
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Zero retry backoff to keep failure-path tests fast — retry logic
			// itself is exercised in TestHandleReady_Retry below.
			h := NewHandlerWithOptions(tt.pinger, logger, DefaultHealthCheckTimeout, 0)

			req := httptest.NewRequest(http.MethodGet, "/ready", nil)
			w := httptest.NewRecorder()

			h.HandleReady(w, req)

			if w.Code != tt.expectedStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.expectedStatus)
			}

			var got Response
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatalf("failed to unmarshal response: %v", err)
			}

			if got != tt.expectedBody {
				t.Errorf("response = %+v, want %+v", got, tt.expectedBody)
			}
		})
	}
}

// TestHandleReady_Retry covers the retry-after-backoff path added for Neon
// tail-latency tolerance. Three scenarios: success on first try (no retry),
// transient failure recovered on retry (200), persistent failure (503).
func TestHandleReady_Retry(t *testing.T) {
	logger := gcplog.NewNoOpLogger()

	t.Run("success on first try makes no second call", func(t *testing.T) {
		pinger := &countingPinger{} // pingErr nil → success
		h := NewHandlerWithOptions(pinger, logger, DefaultHealthCheckTimeout, 0)

		req := httptest.NewRequest(http.MethodGet, "/ready", nil)
		w := httptest.NewRecorder()
		h.HandleReady(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", w.Code)
		}
		if got := pinger.calls.Load(); got != 1 {
			t.Errorf("Ping called %d times, want 1 (no retry on success)", got)
		}
	})

	t.Run("first call fails, second succeeds returns 200", func(t *testing.T) {
		pinger := &sequencePinger{errs: []error{errors.New("transient timeout"), nil}}
		h := NewHandlerWithOptions(pinger, logger, DefaultHealthCheckTimeout, 0)

		req := httptest.NewRequest(http.MethodGet, "/ready", nil)
		w := httptest.NewRecorder()
		h.HandleReady(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200 (retry should recover)", w.Code)
		}
		if got := pinger.calls.Load(); got != 2 {
			t.Errorf("Ping called %d times, want 2 (one initial + one retry)", got)
		}

		var resp Response
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.Database != StatusHealthy {
			t.Errorf("database = %q, want %q", resp.Database, StatusHealthy)
		}
	})

	t.Run("both calls fail returns 503 with one retry", func(t *testing.T) {
		pinger := &countingPinger{pingErr: errors.New("persistent failure")}
		h := NewHandlerWithOptions(pinger, logger, DefaultHealthCheckTimeout, 0)

		req := httptest.NewRequest(http.MethodGet, "/ready", nil)
		w := httptest.NewRecorder()
		h.HandleReady(w, req)

		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", w.Code)
		}
		if got := pinger.calls.Load(); got != 2 {
			t.Errorf("Ping called %d times, want exactly 2 (one initial + one retry, no more)", got)
		}
	})
}

// TestHandleReady_MonitoredEventContract pins the contract between this handler
// and the Terraform log-based metric apigateway_readiness_failures, which filters
// on jsonPayload.event="readiness_db_unhealthy". The metric is supposed to sit at
// zero, so it can't be monitored for its own breakage — if a refactor reworded
// or dropped the event field, the alert would silently stop firing. This test is
// the guard: it fails CI the moment the genuine-failure path stops emitting
// exactly one monitored event, OR a recovered cold start starts emitting one.
func TestHandleReady_MonitoredEventContract(t *testing.T) {
	// Count log records carrying the monitored event, and fail if a transient
	// "retrying" line ever carries it (that would re-introduce the false-page).
	countMonitored := func(t *testing.T, raw string) int {
		t.Helper()
		n := 0
		for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
			if line == "" {
				continue
			}
			var rec struct {
				Message string `json:"message"`
				Event   string `json:"event"`
			}
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("log line is not JSON: %q (%v)", line, err)
			}
			if rec.Event != LogEventReadinessDBUnhealthy {
				continue
			}
			n++
			if strings.Contains(rec.Message, "retrying") {
				t.Errorf("transient retry line carries the monitored event %q; recovered cold starts would false-page", LogEventReadinessDBUnhealthy)
			}
		}
		return n
	}

	exercise := func(pinger Pinger) string {
		var buf bytes.Buffer
		logger := gcplog.NewWithOptions(gcplog.Options{Writer: &buf})
		// Zero backoff: the retry path runs, just without the real sleep.
		h := NewHandlerWithOptions(pinger, logger, DefaultHealthCheckTimeout, 0)
		req := httptest.NewRequest(http.MethodGet, "/ready", nil)
		h.HandleReady(httptest.NewRecorder(), req)
		return buf.String()
	}

	t.Run("genuine failure emits exactly one monitored event", func(t *testing.T) {
		raw := exercise(&countingPinger{pingErr: errors.New("persistent failure")})
		if n := countMonitored(t, raw); n != 1 {
			t.Errorf("monitored events = %d, want exactly 1", n)
		}
	})

	t.Run("recovered cold start emits no monitored event", func(t *testing.T) {
		raw := exercise(&sequencePinger{errs: []error{errors.New("transient timeout"), nil}})
		if n := countMonitored(t, raw); n != 0 {
			t.Errorf("monitored events = %d, want 0 (a recovered probe must not page)", n)
		}
	})
}

// TestHandleReady_JSONOmitEmpty verifies that the Database field is omitted
// from JSON output when empty (nil pinger case).
func TestHandleReady_JSONOmitEmpty(t *testing.T) {
	logger := gcplog.NewNoOpLogger()
	h := NewHandler(nil, logger)

	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()

	h.HandleReady(w, req)

	body := w.Body.String()

	if strings.Contains(body, "database") {
		t.Errorf("JSON output should not contain 'database' key when pinger is nil, got: %s", body)
	}

	if !strings.Contains(body, `"status":"healthy"`) {
		t.Errorf("JSON output should contain status:healthy, got: %s", body)
	}
}

// TestHandleReady_ContentType verifies the response has correct Content-Type header.
func TestHandleReady_ContentType(t *testing.T) {
	logger := gcplog.NewNoOpLogger()
	h := NewHandler(&mockPinger{pingErr: nil}, logger)

	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()

	h.HandleReady(w, req)

	contentType := w.Header().Get("Content-Type")
	if contentType != "application/json" {
		t.Errorf("Content-Type = %q, want %q", contentType, "application/json")
	}
}

// failingCanaryChecker fails the test if CheckTenantCanary is invoked.
type failingCanaryChecker struct {
	t *testing.T
}

func (c *failingCanaryChecker) CheckTenantCanary(_ context.Context, _ string) (bool, bool, bool, error) {
	c.t.Helper()
	c.t.Fatal("CheckTenantCanary must not be called in this scenario")
	return false, false, false, nil
}

type canaryResult struct {
	hasActivities  bool
	hasRoutes      bool
	hasExternalIDs bool
	delay          time.Duration
	err            error
}

type sequenceCanaryChecker struct {
	calls   atomic.Int64
	userIDs []string
	results []canaryResult
}

func (c *sequenceCanaryChecker) CheckTenantCanary(ctx context.Context, userID string) (bool, bool, bool, error) {
	idx := int(c.calls.Add(1) - 1)
	c.userIDs = append(c.userIDs, userID)
	if idx >= len(c.results) {
		idx = len(c.results) - 1
	}
	r := c.results[idx]
	if r.delay > 0 {
		select {
		case <-time.After(r.delay):
		case <-ctx.Done():
			return false, false, false, fmt.Errorf("mock canary canceled: %w", ctx.Err())
		}
	}
	if ctx.Err() != nil {
		return false, false, false, fmt.Errorf("mock canary context done: %w", ctx.Err())
	}
	return r.hasActivities, r.hasRoutes, r.hasExternalIDs, r.err
}

type sequenceSlowPinger struct {
	calls  atomic.Int64
	delays []time.Duration
}

func (p *sequenceSlowPinger) Ping(ctx context.Context) error {
	idx := int(p.calls.Add(1) - 1)
	if idx >= len(p.delays) {
		idx = len(p.delays) - 1
	}
	if d := p.delays[idx]; d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return fmt.Errorf("mock ping canceled: %w", ctx.Err())
		}
	}
	return nil
}

type fakeTenantRLSError struct {
	msg string
}

func (e *fakeTenantRLSError) Error() string          { return e.msg }
func (e *fakeTenantRLSError) IsTenantRLSError() bool { return true }

type structuredLogRecord struct {
	Severity       string `json:"severity"`
	Message        string `json:"message"`
	Event          string `json:"event"`
	Reason         string `json:"reason"`
	Operation      string `json:"operation"`
	ErrorClass     string `json:"error_class"`
	Error          string `json:"error"`
	TenantRead     string `json:"tenant_read"`
	HasActivities  *bool  `json:"has_activities"`
	HasRoutes      *bool  `json:"has_routes"`
	HasExternalIDs *bool  `json:"has_external_ids"`
}

func parseStructuredLogs(t *testing.T, raw string) []structuredLogRecord {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var records []structuredLogRecord
	for _, line := range strings.Split(trimmed, "\n") {
		if line == "" {
			continue
		}
		var rec structuredLogRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %q (%v)", line, err)
		}
		records = append(records, rec)
	}
	return records
}

func TestHandleLive_NeverCallsTenantCanary(t *testing.T) {
	logger := gcplog.NewNoOpLogger()
	h := NewHandler(&failingPinger{t: t}, logger).
		WithTenantCanary(&failingCanaryChecker{t: t}, "canary-user-1")

	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	w := httptest.NewRecorder()
	h.HandleLive(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	body := w.Body.String()
	if strings.Contains(body, "database") || strings.Contains(body, "tenant_read") {
		t.Errorf("HandleLive response must omit database and tenant_read, got: %s", body)
	}
}

const testCanaryUID = "canary-uid-secret-value-999"

func countEvents(records []structuredLogRecord) (dbUnhealthy, rlsErrors, canaryHealthy int) {
	for i := range records {
		switch records[i].Event {
		case LogEventReadinessDBUnhealthy:
			dbUnhealthy++
		case LogEventTenantRLSError:
			rlsErrors++
		case LogEventReadinessCanaryHealthy:
			canaryHealthy++
		}
	}
	return dbUnhealthy, rlsErrors, canaryHealthy
}

func assertBoolField(t *testing.T, name string, got *bool, want bool) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

func assertRLSCanaryEmptyLogContract(t *testing.T, rawLogs string, wantActivities, wantRoutes, wantExternalIDs bool) {
	t.Helper()
	if strings.Contains(rawLogs, testCanaryUID) {
		t.Fatalf("canary log leaked raw user ID %q: %s", testCanaryUID, rawLogs)
	}
	records := parseStructuredLogs(t, rawLogs)
	dbUnhealthy, rlsErrors, canaryHealthy := countEvents(records)
	if rlsErrors != 1 || dbUnhealthy != 0 || canaryHealthy != 0 {
		t.Errorf("events = (dbUnhealthy=%d, rlsErrors=%d, canaryHealthy=%d), want (0, 1, 0); logs: %s",
			dbUnhealthy, rlsErrors, canaryHealthy, rawLogs)
	}
	for i := range records {
		rec := &records[i]
		if rec.Event != LogEventTenantRLSError {
			continue
		}
		if rec.Severity != "ERROR" || rec.Reason != ReasonReadinessCanaryEmpty || rec.Operation != OperationReadinessCanary {
			t.Errorf("unexpected RLS error record: %+v", rec)
		}
		assertBoolField(t, "has_activities", rec.HasActivities, wantActivities)
		assertBoolField(t, "has_routes", rec.HasRoutes, wantRoutes)
		assertBoolField(t, "has_external_ids", rec.HasExternalIDs, wantExternalIDs)
	}
}

func TestHandleReady_TenantCanary_Healthy(t *testing.T) {
	var buf bytes.Buffer
	logger := gcplog.NewWithOptions(gcplog.Options{Writer: &buf})
	checker := &sequenceCanaryChecker{
		results: []canaryResult{{hasActivities: true, hasRoutes: true, hasExternalIDs: true}},
	}
	h := NewHandlerWithOptions(&mockPinger{}, logger, DefaultHealthCheckTimeout, 0).
		WithTenantCanary(checker, testCanaryUID)

	w := httptest.NewRecorder()
	h.HandleReady(w, httptest.NewRequest(http.MethodGet, "/api/ready", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if got := checker.calls.Load(); got != 1 {
		t.Errorf("CheckTenantCanary calls = %d, want 1", got)
	}
	if len(checker.userIDs) != 1 || checker.userIDs[0] != testCanaryUID {
		t.Errorf("CheckTenantCanary userIDs = %v, want [%q]", checker.userIDs, testCanaryUID)
	}

	var resp Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := Response{Status: StatusHealthy, Database: StatusHealthy, TenantRead: StatusHealthy}
	if resp != want {
		t.Errorf("response = %+v, want %+v", resp, want)
	}

	rawLogs := buf.String()
	if strings.Contains(rawLogs, testCanaryUID) {
		t.Fatalf("healthy canary log leaked raw UID %q: %s", testCanaryUID, rawLogs)
	}
	records := parseStructuredLogs(t, rawLogs)
	dbUnhealthy, rlsErrors, canaryHealthy := countEvents(records)
	if dbUnhealthy != 0 || rlsErrors != 0 || canaryHealthy != 1 {
		t.Errorf("events = (dbUnhealthy=%d, rlsErrors=%d, canaryHealthy=%d), want (0, 0, 1); logs: %s",
			dbUnhealthy, rlsErrors, canaryHealthy, rawLogs)
	}
	if len(records) == 1 && (records[0].Severity != "INFO" || records[0].TenantRead != StatusHealthy) {
		t.Errorf("unexpected canary healthy log record: %+v", records[0])
	}
}

// TestHandleReady_TenantCanary_EmptyFailsClosedAndEmitsRLSError pins the
// structured-log monitoring contract shared with
// google_logging_metric.postgres_tenant_rls_errors (reason=readiness_canary_empty).
func TestHandleReady_TenantCanary_EmptyFailsClosedAndEmitsRLSError(t *testing.T) {
	emptyCases := []struct {
		name           string
		hasActivities  bool
		hasRoutes      bool
		hasExternalIDs bool
	}{
		{name: "empty activities fails closed immediately", hasActivities: false, hasRoutes: true, hasExternalIDs: true},
		{name: "empty routes fails closed immediately", hasActivities: true, hasRoutes: false, hasExternalIDs: true},
		{name: "empty external IDs fails closed immediately", hasActivities: true, hasRoutes: true, hasExternalIDs: false},
		{name: "all empty fails closed immediately", hasActivities: false, hasRoutes: false, hasExternalIDs: false},
	}

	for _, tc := range emptyCases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := gcplog.NewWithOptions(gcplog.Options{Writer: &buf})
			checker := &sequenceCanaryChecker{
				results: []canaryResult{{
					hasActivities:  tc.hasActivities,
					hasRoutes:      tc.hasRoutes,
					hasExternalIDs: tc.hasExternalIDs,
				}},
			}
			h := NewHandlerWithOptions(&mockPinger{}, logger, DefaultHealthCheckTimeout, 0).
				WithTenantCanary(checker, testCanaryUID)

			w := httptest.NewRecorder()
			h.HandleReady(w, httptest.NewRequest(http.MethodGet, "/api/ready", nil))

			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", w.Code)
			}
			if got := checker.calls.Load(); got != 1 {
				t.Errorf("CheckTenantCanary calls = %d, want 1 (no retry on clean empty read)", got)
			}
			if strings.Contains(w.Body.String(), testCanaryUID) {
				t.Fatalf("HTTP response leaked raw user ID %q: %s", testCanaryUID, w.Body.String())
			}

			var resp Response
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			want := Response{Status: StatusUnhealthy, Database: StatusHealthy, TenantRead: StatusUnhealthy}
			if resp != want {
				t.Errorf("response = %+v, want %+v", resp, want)
			}
			assertRLSCanaryEmptyLogContract(t, buf.String(), tc.hasActivities, tc.hasRoutes, tc.hasExternalIDs)
		})
	}
}

func TestHandleReady_TenantCanary_TransientRetryRecovers(t *testing.T) {
	var buf bytes.Buffer
	logger := gcplog.NewWithOptions(gcplog.Options{Writer: &buf})
	checker := &sequenceCanaryChecker{
		results: []canaryResult{
			{err: errors.New("transient neon wake timeout for " + testCanaryUID)},
			{hasActivities: true, hasRoutes: true, hasExternalIDs: true},
		},
	}
	h := NewHandlerWithOptions(&mockPinger{}, logger, DefaultHealthCheckTimeout, 0).
		WithTenantCanary(checker, testCanaryUID)

	w := httptest.NewRecorder()
	h.HandleReady(w, httptest.NewRequest(http.MethodGet, "/api/ready", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if got := checker.calls.Load(); got != 2 {
		t.Errorf("CheckTenantCanary calls = %d, want 2", got)
	}
	rawLogs := buf.String()
	if strings.Contains(rawLogs, testCanaryUID) {
		t.Fatalf("retry warning leaked canary UID %q: %s", testCanaryUID, rawLogs)
	}
	dbUnhealthy, rlsErrors, canaryHealthy := countEvents(parseStructuredLogs(t, rawLogs))
	if dbUnhealthy != 0 || rlsErrors != 0 || canaryHealthy != 1 {
		t.Errorf("events = (dbUnhealthy=%d, rlsErrors=%d, canaryHealthy=%d), want (0, 0, 1)",
			dbUnhealthy, rlsErrors, canaryHealthy)
	}
}

func TestHandleReady_TenantCanary_PersistentDBErrorScrubsUID(t *testing.T) {
	var buf bytes.Buffer
	logger := gcplog.NewWithOptions(gcplog.Options{Writer: &buf})
	checker := &sequenceCanaryChecker{
		results: []canaryResult{
			{err: errors.New("connection reset while reading " + testCanaryUID)},
			{err: errors.New("connection reset while reading " + testCanaryUID)},
		},
	}
	h := NewHandlerWithOptions(&mockPinger{}, logger, DefaultHealthCheckTimeout, 0).
		WithTenantCanary(checker, testCanaryUID)

	w := httptest.NewRecorder()
	h.HandleReady(w, httptest.NewRequest(http.MethodGet, "/api/ready", nil))

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	if got := checker.calls.Load(); got != 2 {
		t.Errorf("CheckTenantCanary calls = %d, want 2", got)
	}

	var resp Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := Response{Status: StatusUnhealthy, Database: StatusUnhealthy, TenantRead: StatusUnhealthy}
	if resp != want {
		t.Errorf("response = %+v, want %+v", resp, want)
	}

	rawLogs := buf.String()
	if strings.Contains(rawLogs, testCanaryUID) {
		t.Fatalf("persistent error log leaked canary UID %q: %s", testCanaryUID, rawLogs)
	}
	records := parseStructuredLogs(t, rawLogs)
	dbUnhealthy, rlsErrors, _ := countEvents(records)
	if dbUnhealthy != 1 || rlsErrors != 0 {
		t.Errorf("monitored events = (dbUnhealthy=%d, rlsErrors=%d), want (1, 0)", dbUnhealthy, rlsErrors)
	}
	for i := range records {
		if records[i].Event == LogEventReadinessDBUnhealthy && records[i].ErrorClass != "database_error" {
			t.Errorf("error_class = %q, want database_error", records[i].ErrorClass)
		}
	}
}

func TestHandleReady_TenantCanary_DeterministicRLSErrorDoesNotRetry(t *testing.T) {
	var buf bytes.Buffer
	logger := gcplog.NewWithOptions(gcplog.Options{Writer: &buf})
	checker := &sequenceCanaryChecker{
		results: []canaryResult{{err: &fakeTenantRLSError{msg: "permission denied (SQLSTATE 42501)"}}},
	}
	h := NewHandlerWithOptions(&mockPinger{}, logger, DefaultHealthCheckTimeout, 0).
		WithTenantCanary(checker, testCanaryUID)

	w := httptest.NewRecorder()
	h.HandleReady(w, httptest.NewRequest(http.MethodGet, "/api/ready", nil))

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	if got := checker.calls.Load(); got != 1 {
		t.Errorf("CheckTenantCanary calls = %d, want 1 (deterministic RLS error must not retry)", got)
	}
	var resp Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := Response{Status: StatusUnhealthy, Database: StatusHealthy, TenantRead: StatusUnhealthy}
	if resp != want {
		t.Errorf("response = %+v, want %+v", resp, want)
	}
	dbUnhealthy, rlsErrors, canaryHealthy := countEvents(parseStructuredLogs(t, buf.String()))
	if dbUnhealthy != 0 || rlsErrors != 0 || canaryHealthy != 0 {
		t.Errorf("handler events = (dbUnhealthy=%d, rlsErrors=%d, canaryHealthy=%d), want (0, 0, 0)",
			dbUnhealthy, rlsErrors, canaryHealthy)
	}
}

// TestHandleReady_SharedDeadlineFitsHTTPWriteTimeout verifies against a real
// http.Server with a tight WriteTimeout that a slow successful Ping followed by
// a hanging canary completes with a valid JSON 503 within one shared readiness
// budget (2*timeout + retryBackoff) rather than hitting WriteTimeout.
func TestHandleReady_SharedDeadlineFitsHTTPWriteTimeout(t *testing.T) {
	var buf bytes.Buffer
	logger := gcplog.NewWithOptions(gcplog.Options{Writer: &buf})
	const (
		attemptTimeout = 100 * time.Millisecond
		backoff        = 20 * time.Millisecond
		// Shared budget = 2*100ms + 20ms = 220ms; WriteTimeout gives realistic
		// margin (350ms) matching 21s budget inside 30s production WriteTimeout.
		writeTimeout = 350 * time.Millisecond
	)

	// Attempt 1 times out at 100ms, sleeps 20ms backoff, attempt 2 succeeds in
	// 50ms (170ms elapsed), leaving ~50ms in the 220ms shared budget for the
	// hanging canary — which must cancel cleanly and write a complete JSON 503
	// well before the 350ms HTTP WriteTimeout.
	pinger := &sequenceSlowPinger{delays: []time.Duration{500 * time.Millisecond, 50 * time.Millisecond}}
	checker := &sequenceCanaryChecker{
		results: []canaryResult{{delay: 2 * time.Second}},
	}
	h := NewHandlerWithOptions(pinger, logger, attemptTimeout, backoff).
		WithTenantCanary(checker, testCanaryUID)

	ts := httptest.NewUnstartedServer(http.HandlerFunc(h.HandleReady))
	ts.Config.WriteTimeout = writeTimeout
	ts.Start()
	defer ts.Close()

	start := time.Now()
	resp, err := ts.Client().Get(ts.URL + "/api/ready")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("GET /api/ready failed (likely hit WriteTimeout): %v (elapsed=%v)", err, elapsed)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Errorf("close response body: %v", closeErr)
		}
	}()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (elapsed=%v)", resp.StatusCode, elapsed)
	}
	if elapsed >= writeTimeout {
		t.Errorf("elapsed %v >= WriteTimeout %v", elapsed, writeTimeout)
	}
	var body Response
	if decErr := json.NewDecoder(resp.Body).Decode(&body); decErr != nil {
		t.Fatalf("decode response JSON: %v", decErr)
	}
	want := Response{Status: StatusUnhealthy, Database: StatusUnhealthy, TenantRead: StatusUnhealthy}
	if body != want {
		t.Errorf("body = %+v, want %+v", body, want)
	}
	if got := checker.calls.Load(); got != 1 {
		t.Errorf("canary calls = %d, want 1 (budget exhausted on first canary timeout, no second attempt)", got)
	}
}

func TestHandleReady_TenantCanary_Guardrails(t *testing.T) {
	t.Run("nil checker with configured canary UID fails closed with 503", func(t *testing.T) {
		var buf bytes.Buffer
		logger := gcplog.NewWithOptions(gcplog.Options{Writer: &buf})
		h := NewHandlerWithOptions(&mockPinger{}, logger, DefaultHealthCheckTimeout, 0).
			WithTenantCanary(nil, testCanaryUID)

		w := httptest.NewRecorder()
		h.HandleReady(w, httptest.NewRequest(http.MethodGet, "/api/ready", nil))

		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", w.Code)
		}
		var resp Response
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.TenantRead != StatusUnhealthy || resp.Status != StatusUnhealthy {
			t.Errorf("response = %+v, want unhealthy status and tenant_read", resp)
		}
		dbUnhealthy, _, _ := countEvents(parseStructuredLogs(t, buf.String()))
		if dbUnhealthy != 1 {
			t.Errorf("readiness_db_unhealthy events = %d, want 1", dbUnhealthy)
		}
	})

	t.Run("empty canary UID skips canary, omits tenant_read, and emits readiness_ping_healthy", func(t *testing.T) {
		var buf bytes.Buffer
		logger := gcplog.NewWithOptions(gcplog.Options{Writer: &buf})
		h := NewHandlerWithOptions(&mockPinger{}, logger, DefaultHealthCheckTimeout, 0).
			WithTenantCanary(&failingCanaryChecker{t: t}, "")

		w := httptest.NewRecorder()
		h.HandleReady(w, httptest.NewRequest(http.MethodGet, "/api/ready", nil))

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		if strings.Contains(w.Body.String(), "tenant_read") {
			t.Errorf("response should omit tenant_read when canary is disabled, got: %s", w.Body.String())
		}
		records := parseStructuredLogs(t, buf.String())
		if len(records) != 1 || records[0].Event != LogEventReadinessPingHealthy || records[0].Severity != "INFO" {
			t.Errorf("ping-only healthy logs = %+v, want single INFO %q event", records, LogEventReadinessPingHealthy)
		}
	})

	t.Run("failed database ping skips canary", func(t *testing.T) {
		logger := gcplog.NewNoOpLogger()
		h := NewHandlerWithOptions(&mockPinger{pingErr: errors.New("db down")}, logger, DefaultHealthCheckTimeout, 0).
			WithTenantCanary(&failingCanaryChecker{t: t}, testCanaryUID)

		w := httptest.NewRecorder()
		h.HandleReady(w, httptest.NewRequest(http.MethodGet, "/api/ready", nil))

		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", w.Code)
		}
		if strings.Contains(w.Body.String(), "tenant_read") {
			t.Errorf("response should omit tenant_read when DB ping failed, got: %s", w.Body.String())
		}
	})

	t.Run("WithTenantCanary does not mutate base handler", func(t *testing.T) {
		logger := gcplog.NewNoOpLogger()
		base := NewHandlerWithOptions(&mockPinger{}, logger, DefaultHealthCheckTimeout, 0)
		_ = base.WithTenantCanary(&failingCanaryChecker{t: t}, testCanaryUID)

		w := httptest.NewRecorder()
		base.HandleReady(w, httptest.NewRequest(http.MethodGet, "/api/ready", nil))

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		if strings.Contains(w.Body.String(), "tenant_read") {
			t.Errorf("base handler should remain without tenant canary, got: %s", w.Body.String())
		}
	})
}
