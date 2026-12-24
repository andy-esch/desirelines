package httpadapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	webhookproto "github.com/andy-esch/desirelines/packages/dispatcher/adapters/proto"
	"github.com/andy-esch/desirelines/packages/dispatcher/ports"
	"github.com/andy-esch/desirelines/packages/dispatcher/ports/portstest"
	"github.com/andy-esch/desirelines/packages/dispatcher/types/generated"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/apierrors"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Test constants for webhook event data.
// Using descriptive names makes test intent clearer.
const (
	testEventTime      = 1234567890 // Unix timestamp for test events
	testObjectID       = 12345      // Strava activity ID
	testOwnerID        = 67890      // Strava athlete ID
	testSubscriptionID = 123        // Webhook subscription ID
)

// parseErrorResponse parses a JSON error response body.
// Returns nil if parsing fails (e.g., for non-JSON responses).
func parseErrorResponse(body string) *apierrors.ErrorResponse {
	var resp apierrors.ErrorResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return nil
	}
	return &resp
}

func TestHandler_HandleVerification(t *testing.T) {
	tests := []struct {
		name           string
		method         string
		queryParams    map[string]string
		mockVerify     string
		mockVerifyErr  error
		expectedStatus int
		expectedCode   string // Machine-readable error code (use instead of message matching)
		expectedBody   string // For success responses only
	}{
		{
			name:   "Valid subscription request",
			method: "GET",
			queryParams: map[string]string{
				"hub.mode":         "subscribe",
				"hub.challenge":    "challenge-token",
				"hub.verify_token": "valid-token",
			},
			mockVerify:     "valid-token",
			expectedStatus: http.StatusOK,
			expectedBody:   `{"hub.challenge":"challenge-token"}`,
		},
		{
			name:   "Invalid verify token",
			method: "GET",
			queryParams: map[string]string{
				"hub.mode":         "subscribe",
				"hub.challenge":    "challenge-token",
				"hub.verify_token": "invalid-token",
			},
			mockVerify:     "valid-token",
			expectedStatus: http.StatusUnauthorized,
			expectedCode:   "INVALID_VERIFY_TOKEN",
		},
		{
			name:   "Invalid hub mode",
			method: "GET",
			queryParams: map[string]string{
				"hub.mode":         "invalid",
				"hub.challenge":    "challenge-token",
				"hub.verify_token": "valid-token",
			},
			mockVerify:     "valid-token",
			expectedStatus: http.StatusBadRequest,
			expectedCode:   "INVALID_HUB_MODE",
		},
		{
			name:   "Configuration error",
			method: "GET",
			queryParams: map[string]string{
				"hub.mode":         "subscribe",
				"hub.challenge":    "challenge-token",
				"hub.verify_token": "valid-token",
			},
			mockVerifyErr:  errors.New("config error"),
			expectedStatus: http.StatusInternalServerError,
			expectedCode:   "CONFIG_ERROR",
		},
		{
			name:   "Empty challenge",
			method: "GET",
			queryParams: map[string]string{
				"hub.mode":         "subscribe",
				"hub.challenge":    "",
				"hub.verify_token": "valid-token",
			},
			mockVerify:     "valid-token",
			expectedStatus: http.StatusBadRequest,
			expectedCode:   "INVALID_CHALLENGE",
		},
		{
			name:   "Oversized challenge",
			method: "GET",
			queryParams: map[string]string{
				"hub.mode":         "subscribe",
				"hub.challenge":    strings.Repeat("x", 257),
				"hub.verify_token": "valid-token",
			},
			mockVerify:     "valid-token",
			expectedStatus: http.StatusBadRequest,
			expectedCode:   "INVALID_CHALLENGE",
		},
		{
			// H1: subtle.ConstantTimeCompare returns 1 for empty-vs-empty.
			// A SecretProvider that yields ("", nil) must not let the handler
			// echo hub.challenge back to an arbitrary caller.
			name:   "Empty configured verify token",
			method: "GET",
			queryParams: map[string]string{
				"hub.mode":         "subscribe",
				"hub.challenge":    "challenge-token",
				"hub.verify_token": "",
			},
			mockVerify:     "",
			expectedStatus: http.StatusInternalServerError,
			expectedCode:   "CONFIG_ERROR",
		},
		{
			// H1 (inbound side): empty hub.verify_token from caller must be
			// rejected as unauthorized regardless of how the configured
			// verifyToken compares — defense-in-depth against any future
			// loosening of the loader-side guard.
			name:   "Empty inbound verify token",
			method: "GET",
			queryParams: map[string]string{
				"hub.mode":         "subscribe",
				"hub.challenge":    "challenge-token",
				"hub.verify_token": "",
			},
			mockVerify:     "valid-token",
			expectedStatus: http.StatusUnauthorized,
			expectedCode:   "INVALID_VERIFY_TOKEN",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := gcplog.NewNoOpLogger()
			mockSecrets := &portstest.MockSecretProvider{
				VerifyToken: tt.mockVerify,
				Err:         tt.mockVerifyErr,
			}
			mockPublisher := &portstest.MockPublisher{}
			mockStrava := &portstest.MockStravaClient{}

			handler := NewHandler(mockPublisher, &portstest.MockPublisher{}, mockSecrets, mockStrava, &portstest.MockTokenStore{}, &portstest.MockConnectionResolver{}, portstest.NewAllowAllMockAllowlist(), log, testHandlerConfig())
			router := handler.RegisterRoutes()

			req := httptest.NewRequest(tt.method, testWebhookPath, nil)
			q := req.URL.Query()
			for k, v := range tt.queryParams {
				q.Add(k, v)
			}
			req.URL.RawQuery = q.Encode()

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != tt.expectedStatus {
				t.Errorf("expected status %d, got %d", tt.expectedStatus, w.Code)
			}

			// Check error code for error responses (more robust than message matching)
			if tt.expectedCode != "" {
				errResp := parseErrorResponse(w.Body.String())
				if errResp == nil {
					t.Errorf("expected JSON error response with code %q, got non-JSON: %q", tt.expectedCode, w.Body.String())
				} else if errResp.Code != tt.expectedCode {
					t.Errorf("expected error code %q, got %q", tt.expectedCode, errResp.Code)
				}
			} else if tt.expectedBody != "" {
				// For success responses, check body contains expected content
				if !strings.Contains(w.Body.String(), tt.expectedBody) {
					t.Errorf("expected body to contain %q, got %q", tt.expectedBody, w.Body.String())
				}
			}
		})
	}
}

func TestHandler_HandleEvent(t *testing.T) {
	// Use StravaWebhookJSON to simulate incoming JSON payload from Strava (string enums)
	validPayload := webhookproto.StravaWebhookJSON{
		AspectType:     "create",
		EventTime:      testEventTime,
		ObjectID:       testObjectID,
		ObjectType:     "activity",
		OwnerID:        testOwnerID,
		SubscriptionID: testSubscriptionID,
		Updates:        map[string]any{},
	}

	tests := []handleEventTestCase{
		{
			name:           "Valid create event with enrichment",
			method:         "POST",
			contentType:    "application/json",
			payload:        validPayload,
			mockSubID:      testSubscriptionID,
			stravaResult:   []byte(`{"id":12345,"name":"Morning Run"}`),
			expectedStatus: http.StatusOK,
			expectedBody:   "published",
		},
		{
			name:        "Valid update event (no Strava fetch)",
			method:      "POST",
			contentType: "application/json",
			payload: webhookproto.StravaWebhookJSON{
				AspectType:     "update",
				EventTime:      testEventTime,
				ObjectID:       testObjectID,
				ObjectType:     "activity",
				OwnerID:        testOwnerID,
				SubscriptionID: testSubscriptionID,
				Updates:        map[string]any{"title": "Evening Run"},
			},
			mockSubID:      testSubscriptionID,
			expectedStatus: http.StatusOK,
			expectedBody:   "published",
		},
		{
			name:        "Valid delete event (no Strava fetch)",
			method:      "POST",
			contentType: "application/json",
			payload: webhookproto.StravaWebhookJSON{
				AspectType:     "delete",
				EventTime:      testEventTime,
				ObjectID:       testObjectID,
				ObjectType:     "activity",
				OwnerID:        testOwnerID,
				SubscriptionID: testSubscriptionID,
			},
			mockSubID:      testSubscriptionID,
			expectedStatus: http.StatusOK,
			expectedBody:   "published",
		},
		{
			name:           "Invalid method",
			method:         "PUT",
			contentType:    "application/json",
			payload:        validPayload,
			expectedStatus: http.StatusMethodNotAllowed,
			expectedBody:   "", // chi default 405 body
		},
		{
			name:           "Invalid content type",
			method:         "POST",
			contentType:    "text/plain",
			payload:        validPayload,
			expectedStatus: http.StatusUnsupportedMediaType,
			expectedCode:   "INVALID_CONTENT_TYPE",
		},
		{
			name:           "Invalid JSON",
			method:         "POST",
			contentType:    "application/json",
			payload:        "invalid-json",
			expectedStatus: http.StatusBadRequest,
			expectedCode:   "INVALID_JSON",
		},
		{
			name:           "Parse error (missing object_type)",
			method:         "POST",
			contentType:    "application/json",
			payload:        webhookproto.StravaWebhookJSON{AspectType: "create"}, // Missing object_type fails at parse
			expectedStatus: http.StatusBadRequest,
			expectedCode:   "INVALID_JSON",
		},
		{
			name:           "Configuration error",
			method:         "POST",
			contentType:    "application/json",
			payload:        validPayload,
			mockSubErr:     errors.New("config error"),
			expectedStatus: http.StatusInternalServerError,
			expectedCode:   "CONFIG_ERROR",
		},
		{
			name:           "Invalid subscription ID",
			method:         "POST",
			contentType:    "application/json",
			payload:        validPayload,
			mockSubID:      999, // Mismatch
			expectedStatus: http.StatusUnauthorized,
			expectedCode:   "INVALID_SUBSCRIPTION_ID",
		},
		{
			name:        "Non-deauth athlete create event acknowledged",
			method:      "POST",
			contentType: "application/json",
			payload: webhookproto.StravaWebhookJSON{
				AspectType:     "create",
				EventTime:      testEventTime,
				ObjectID:       testObjectID,
				ObjectType:     "athlete",
				OwnerID:        testOwnerID,
				SubscriptionID: testSubscriptionID,
			},
			mockSubID:      testSubscriptionID,
			expectedStatus: http.StatusOK,
			expectedBody:   "acknowledged",
		},
		{
			name:           "Publish error",
			method:         "POST",
			contentType:    "application/json",
			payload:        validPayload,
			mockSubID:      testSubscriptionID,
			stravaResult:   []byte(`{"id":12345}`),
			publishErr:     errors.New("publish failed"),
			expectedStatus: http.StatusInternalServerError,
			expectedCode:   "PUBLISH_FAILED",
		},
		{
			name:           "Strava fetch failure returns 500",
			method:         "POST",
			contentType:    "application/json",
			payload:        validPayload,
			mockSubID:      testSubscriptionID,
			stravaErr:      errors.New("strava API error"),
			expectedStatus: http.StatusInternalServerError,
			expectedCode:   "STRAVA_FETCH_FAILED",
		},
		{
			name:           "Oversized request body",
			method:         "POST",
			contentType:    "application/json",
			payload:        strings.Repeat("x", 1<<20+1), // Exceeds DefaultMaxRequestBodySize (1MB)
			mockSubID:      testSubscriptionID,
			expectedStatus: http.StatusBadRequest,
			expectedCode:   "READ_FAILED",
		},
		{
			name:        "Validation failure (event_time=0)",
			method:      "POST",
			contentType: "application/json",
			payload: webhookproto.StravaWebhookJSON{
				AspectType:     "create",
				EventTime:      0, // Passes parse but fails Validate
				ObjectID:       testObjectID,
				ObjectType:     "activity",
				OwnerID:        testOwnerID,
				SubscriptionID: testSubscriptionID,
			},
			mockSubID:      testSubscriptionID,
			expectedStatus: http.StatusBadRequest,
			expectedCode:   "VALIDATION_FAILED",
		},
		{
			name:           "Strava 404 publishes without activity data",
			method:         "POST",
			contentType:    "application/json",
			payload:        validPayload,
			mockSubID:      testSubscriptionID,
			stravaErr:      ports.ErrActivityNotFound,
			expectedStatus: http.StatusOK,
			expectedBody:   "published",
		},
		{
			// Stray webhook for an athlete who holds a Strava OAuth grant
			// against this app but is not allowlisted in this environment.
			// Acked silently — Strava should not retry, and we never call
			// Strava since there's nothing to fetch.
			name:           "Non-allowlisted owner acknowledged without fetching",
			method:         "POST",
			contentType:    "application/json",
			payload:        validPayload,
			mockSubID:      testSubscriptionID,
			mockAllowlist:  &portstest.MockAllowlist{Allowed: false},
			expectedStatus: http.StatusOK,
			expectedBody:   "acknowledged",
		},
		{
			// Orphan: athlete IS allowlisted but Firestore tokens are
			// missing. Real bug worth alerting on. We still ack so Strava
			// stops retrying — no amount of retry will materialize the
			// missing tokens.
			name:           "Allowlisted owner with no tokens (orphan) acknowledged",
			method:         "POST",
			contentType:    "application/json",
			payload:        validPayload,
			mockSubID:      testSubscriptionID,
			mockAllowlist:  portstest.NewAllowAllMockAllowlist(),
			stravaErr:      ports.ErrTokenNotFound,
			expectedStatus: http.StatusOK,
			expectedBody:   "acknowledged",
		},
		{
			// Same as above but with the *wrapped* error the real Strava
			// client emits (see strava/client.go: `get tokens for athlete %d: %w`).
			// Locks in errors.Is unwrapping — a future refactor that loses
			// %w would silently route orphans to the 500 default branch.
			name:           "Allowlisted owner with wrapped ErrTokenNotFound (orphan) acknowledged",
			method:         "POST",
			contentType:    "application/json",
			payload:        validPayload,
			mockSubID:      testSubscriptionID,
			mockAllowlist:  portstest.NewAllowAllMockAllowlist(),
			stravaErr:      fmt.Errorf("get tokens for athlete %d: %w", int64(testOwnerID), ports.ErrTokenNotFound),
			expectedStatus: http.StatusOK,
			expectedBody:   "acknowledged",
		},
		{
			// A dead refresh token fails every redelivery the same way, so a
			// 500 would only buy Strava's retries and burn the availability SLO.
			// Wrapped the way the Strava client wraps it.
			name:           "Allowlisted owner whose refresh token Strava rejects acknowledged",
			method:         "POST",
			contentType:    "application/json",
			payload:        validPayload,
			mockSubID:      testSubscriptionID,
			mockAllowlist:  portstest.NewAllowAllMockAllowlist(),
			stravaErr:      fmt.Errorf("%w: proactive token refresh failed: %w", ports.ErrStravaAuthFailed, ports.ErrRefreshTokenRejected),
			expectedStatus: http.StatusOK,
			expectedBody:   "acknowledged",
		},
		{
			// A refresh that succeeded proves the grant is alive, so a 401 that
			// persists afterwards is not evidence the athlete must re-authorize.
			name:           "Allowlisted owner still unauthorized after a token refresh returns 500",
			method:         "POST",
			contentType:    "application/json",
			payload:        validPayload,
			mockSubID:      testSubscriptionID,
			mockAllowlist:  portstest.NewAllowAllMockAllowlist(),
			stravaErr:      fmt.Errorf("%w: still unauthorized after token refresh", ports.ErrStravaAuthFailed),
			expectedStatus: http.StatusInternalServerError,
			expectedCode:   ErrCodeStravaFetchFailed,
		},
		{
			// Transient allowlist failure (Firestore unreachable, etc.) —
			// fail-closed with 500 so Strava retries within its 3-attempt
			// cap. Better than silently dropping a legitimate user's event
			// because the lookup hiccupped.
			name:           "Allowlist read error returns 500",
			method:         "POST",
			contentType:    "application/json",
			payload:        validPayload,
			mockSubID:      testSubscriptionID,
			mockAllowlist:  &portstest.MockAllowlist{Err: errors.New("firestore unavailable")},
			expectedStatus: http.StatusInternalServerError,
			expectedCode:   "ALLOWLIST_CHECK_FAILED",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runHandleEventTest(t, &tt)
		})
	}
}

type handleEventTestCase struct {
	name             string
	method           string
	contentType      string
	payload          any
	mockSubID        int32
	mockSubErr       error
	publishErr       error
	deauthPublishErr error
	stravaResult     []byte
	stravaErr        error
	// stravaVerifyStatus / stravaVerifyErr drive deauth confirmation. The zero
	// status is unknown and therefore fails closed unless a case opts in.
	stravaVerifyStatus  ports.GrantStatus
	stravaVerifyErr     error
	mockTokenStore      *portstest.MockTokenStore
	mockDeauthPublisher *portstest.MockPublisher
	mockAllowlist       *portstest.MockAllowlist
	expectedStatus      int
	expectedCode        string
	expectedBody        string
}

func mockTokenStoreOrDefault(ts *portstest.MockTokenStore) *portstest.MockTokenStore {
	if ts != nil {
		return ts
	}
	return &portstest.MockTokenStore{}
}

func mockDeauthPublisherOrDefault(pub *portstest.MockPublisher, publishErr error) *portstest.MockPublisher {
	if pub != nil {
		return pub
	}
	return &portstest.MockPublisher{PublishErr: publishErr}
}

func allowlistOrDefault(a *portstest.MockAllowlist) *portstest.MockAllowlist {
	if a != nil {
		return a
	}
	return portstest.NewAllowAllMockAllowlist()
}

func runHandleEventTest(t *testing.T, tt *handleEventTestCase) {
	log := gcplog.NewNoOpLogger()
	mockSecrets := &portstest.MockSecretProvider{
		SubscriptionID: tt.mockSubID,
		Err:            tt.mockSubErr,
	}
	mockPublisher := &portstest.MockPublisher{
		PublishErr: tt.publishErr,
	}
	mockDeauthPublisher := mockDeauthPublisherOrDefault(tt.mockDeauthPublisher, tt.deauthPublishErr)
	mockStrava := &portstest.MockStravaClient{
		FetchResult:  tt.stravaResult,
		FetchErr:     tt.stravaErr,
		VerifyStatus: tt.stravaVerifyStatus,
		VerifyErr:    tt.stravaVerifyErr,
	}

	handler := NewHandler(mockPublisher, mockDeauthPublisher, mockSecrets, mockStrava, mockTokenStoreOrDefault(tt.mockTokenStore), &portstest.MockConnectionResolver{}, allowlistOrDefault(tt.mockAllowlist), log, testHandlerConfig())
	router := handler.RegisterRoutes()

	var body []byte
	if s, ok := tt.payload.(string); ok {
		body = []byte(s)
	} else {
		var marshalErr error
		body, marshalErr = json.Marshal(tt.payload)
		if marshalErr != nil {
			t.Fatalf("Failed to marshal payload: %v", marshalErr)
		}
	}

	req := httptest.NewRequest(tt.method, testWebhookPath, bytes.NewReader(body))
	if tt.contentType != "" {
		req.Header.Set("Content-Type", tt.contentType)
	}

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != tt.expectedStatus {
		t.Errorf("expected status %d, got %d (body: %s)", tt.expectedStatus, w.Code, w.Body.String())
	}

	// Check error code for error responses (more robust than message matching)
	if tt.expectedCode != "" {
		errResp := parseErrorResponse(w.Body.String())
		if errResp == nil {
			t.Errorf("expected JSON error response with code %q, got non-JSON: %q", tt.expectedCode, w.Body.String())
		} else if errResp.Code != tt.expectedCode {
			t.Errorf("expected error code %q, got %q", tt.expectedCode, errResp.Code)
		}
	} else if tt.expectedBody != "" {
		// For success responses, check body contains expected content
		if !strings.Contains(w.Body.String(), tt.expectedBody) {
			t.Errorf("expected body to contain %q, got %q", tt.expectedBody, w.Body.String())
		}
	}

	// Verify published enriched events for successful publishes
	if tt.expectedStatus == http.StatusOK && len(mockPublisher.Published) > 0 {
		enriched := mockPublisher.Published[0]
		if enriched.Event == nil {
			t.Fatal("published enriched event has nil Event")
		}
		event := enriched.Event
		if event.ObjectId != testObjectID {
			t.Errorf("expected object_id %d, got %d", testObjectID, event.ObjectId)
		}
		if event.ObjectType != generated.ObjectType_OBJECT_TYPE_ACTIVITY {
			t.Errorf("expected object_type ACTIVITY, got %v", event.ObjectType)
		}
	}
}

func TestHandler_AthleteDeauth(t *testing.T) { //nolint:gocyclo // Parent test groups independent deauth scenarios.
	deauthDeletePayload := webhookproto.StravaWebhookJSON{
		AspectType:     "delete",
		EventTime:      testEventTime,
		ObjectID:       testOwnerID,
		ObjectType:     "athlete",
		OwnerID:        testOwnerID,
		SubscriptionID: testSubscriptionID,
	}

	t.Run("Deauth delete deletes tokens and publishes to deauth topic", func(t *testing.T) {
		mockTokens := &portstest.MockTokenStore{}
		mockDeauth := &portstest.MockPublisher{}
		tt := handleEventTestCase{
			stravaVerifyStatus:  ports.GrantRevoked,
			method:              "POST",
			contentType:         "application/json",
			payload:             deauthDeletePayload,
			mockSubID:           testSubscriptionID,
			mockTokenStore:      mockTokens,
			mockDeauthPublisher: mockDeauth,
			expectedStatus:      http.StatusOK,
			expectedBody:        "acknowledged",
		}
		runHandleEventTest(t, &tt)

		if len(mockTokens.DeletedOwners) != 1 || mockTokens.DeletedOwners[0] != portstest.LegacyOwner(testOwnerID) {
			t.Errorf("expected DeleteTokens called with athlete %d, got %v", testOwnerID, mockTokens.DeletedOwners)
		}
		// Verify deauth event was published to deauth publisher, not activity publisher
		if len(mockDeauth.Published) != 1 {
			t.Errorf("expected 1 event published to deauth topic, got %d", len(mockDeauth.Published))
		}
	})

	t.Run("Deauth update with authorized false deletes tokens and publishes", func(t *testing.T) {
		mockTokens := &portstest.MockTokenStore{}
		tt := handleEventTestCase{
			stravaVerifyStatus: ports.GrantRevoked,
			method:             "POST",
			contentType:        "application/json",
			payload: webhookproto.StravaWebhookJSON{
				AspectType:     "update",
				EventTime:      testEventTime,
				ObjectID:       testOwnerID,
				ObjectType:     "athlete",
				OwnerID:        testOwnerID,
				SubscriptionID: testSubscriptionID,
				Updates:        map[string]any{"authorized": "false"},
			},
			mockSubID:      testSubscriptionID,
			mockTokenStore: mockTokens,
			expectedStatus: http.StatusOK,
			expectedBody:   "acknowledged",
		}
		runHandleEventTest(t, &tt)

		if len(mockTokens.DeletedOwners) != 1 || mockTokens.DeletedOwners[0] != portstest.LegacyOwner(testOwnerID) {
			t.Errorf("expected DeleteTokens called with athlete %d, got %v", testOwnerID, mockTokens.DeletedOwners)
		}
	})

	t.Run("Deauth invalidates the allowlist cache for the owner", func(t *testing.T) {
		// F2 wiring: without this, a straggler webhook after deauth would read a
		// stale cached allowed=true, find tokens gone, and trip the HIGH orphan alert.
		mockTokens := &portstest.MockTokenStore{}
		mockAllow := portstest.NewAllowAllMockAllowlist()
		tt := handleEventTestCase{
			stravaVerifyStatus: ports.GrantRevoked,
			method:             "POST",
			contentType:        "application/json",
			payload: webhookproto.StravaWebhookJSON{
				AspectType:     "update",
				EventTime:      testEventTime,
				ObjectID:       testOwnerID,
				ObjectType:     "athlete",
				OwnerID:        testOwnerID,
				SubscriptionID: testSubscriptionID,
				Updates:        map[string]any{"authorized": "false"},
			},
			mockSubID:      testSubscriptionID,
			mockTokenStore: mockTokens,
			mockAllowlist:  mockAllow,
			expectedStatus: http.StatusOK,
			expectedBody:   "acknowledged",
		}
		runHandleEventTest(t, &tt)

		want := strconv.FormatInt(testOwnerID, 10)
		if len(mockAllow.InvalidatedWith) != 1 || mockAllow.InvalidatedWith[0] != want {
			t.Errorf("expected allowlist Invalidate(%q) on deauth, got %v", want, mockAllow.InvalidatedWith)
		}
	})

	t.Run("Deauth update with BOOLEAN authorized false deletes tokens (type-drift)", func(t *testing.T) {
		mockTokens := &portstest.MockTokenStore{}
		tt := handleEventTestCase{
			stravaVerifyStatus: ports.GrantRevoked,
			method:             "POST",
			contentType:        "application/json",
			payload: webhookproto.StravaWebhookJSON{
				AspectType:     "update",
				EventTime:      testEventTime,
				ObjectID:       testOwnerID,
				ObjectType:     "athlete",
				OwnerID:        testOwnerID,
				SubscriptionID: testSubscriptionID,
				// Strava has been observed to send a bare JSON boolean here; it must still
				// parse AND be detected as a deauth (this used to 400 → tokens leaked).
				Updates: map[string]any{"authorized": false},
			},
			mockSubID:      testSubscriptionID,
			mockTokenStore: mockTokens,
			expectedStatus: http.StatusOK,
			expectedBody:   "acknowledged",
		}
		runHandleEventTest(t, &tt)

		if len(mockTokens.DeletedOwners) != 1 || mockTokens.DeletedOwners[0] != portstest.LegacyOwner(testOwnerID) {
			t.Errorf("expected DeleteTokens called with athlete %d, got %v", testOwnerID, mockTokens.DeletedOwners)
		}
	})

	t.Run("Deauth with token deletion failure still publishes and returns 200", func(t *testing.T) {
		mockTokens := &portstest.MockTokenStore{
			DeleteErr: errors.New("firestore unavailable"),
		}
		tt := handleEventTestCase{
			stravaVerifyStatus: ports.GrantRevoked,
			method:             "POST",
			contentType:        "application/json",
			payload:            deauthDeletePayload,
			mockSubID:          testSubscriptionID,
			mockTokenStore:     mockTokens,
			expectedStatus:     http.StatusOK,
			expectedBody:       "acknowledged",
		}
		runHandleEventTest(t, &tt)

		if len(mockTokens.DeletedOwners) != 1 {
			t.Errorf("expected DeleteTokens to be called, got %v", mockTokens.DeletedOwners)
		}
	})

	t.Run("Deauth with publish failure returns 500", func(t *testing.T) {
		mockTokens := &portstest.MockTokenStore{}
		tt := handleEventTestCase{
			stravaVerifyStatus: ports.GrantRevoked,
			method:             "POST",
			contentType:        "application/json",
			payload:            deauthDeletePayload,
			mockSubID:          testSubscriptionID,
			mockTokenStore:     mockTokens,
			deauthPublishErr:   errors.New("pubsub unavailable"),
			expectedStatus:     http.StatusInternalServerError,
			expectedCode:       "DEAUTH_FAILED",
		}
		runHandleEventTest(t, &tt)
		if got := mockTokens.DeletedCount(); got != 0 {
			t.Errorf("DeleteTokens called %d times before durable publish, want 0", got)
		}
	})

	t.Run("Publish failure retains tokens so redelivery can complete cleanup", func(t *testing.T) {
		body, err := json.Marshal(deauthDeletePayload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		mockTokens := &portstest.MockTokenStore{}
		mockDeauth := &portstest.MockPublisher{PublishErr: errors.New("pubsub unavailable")}
		mockStrava := &portstest.MockStravaClient{VerifyStatus: ports.GrantRevoked}
		mockAllow := portstest.NewAllowAllMockAllowlist()
		handler := NewHandler(
			&portstest.MockPublisher{}, mockDeauth,
			&portstest.MockSecretProvider{SubscriptionID: testSubscriptionID},
			mockStrava, mockTokens, &portstest.MockConnectionResolver{}, mockAllow, gcplog.NewNoOpLogger(), testHandlerConfig(),
		)
		router := handler.RegisterRoutes()
		post := func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, testWebhookPath, bytes.NewReader(body))
			req.Header.Set("Content-Type", contentTypeJSON)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			return w
		}

		if w := post(); w.Code != http.StatusInternalServerError {
			t.Fatalf("first status = %d, want 500", w.Code)
		}
		if got := mockTokens.DeletedCount(); got != 0 {
			t.Fatalf("first delivery deleted tokens %d times, want 0", got)
		}
		if got := len(mockAllow.InvalidatedWith); got != 0 {
			t.Fatalf("first delivery invalidated allowlist %d times, want 0", got)
		}

		mockDeauth.PublishErr = nil
		if w := post(); w.Code != http.StatusOK {
			t.Fatalf("redelivery status = %d, want 200 (body: %s)", w.Code, w.Body.String())
		}
		if got := mockStrava.VerifyCalledCount(); got != 2 {
			t.Errorf("VerifyGrant calls = %d, want 2", got)
		}
		if got := mockDeauth.PublishedCount(); got != 1 {
			t.Errorf("successful deauth publishes = %d, want 1", got)
		}
		if got := mockTokens.DeletedCount(); got != 1 {
			t.Errorf("DeleteTokens calls after redelivery = %d, want 1", got)
		}
	})

	t.Run("Deauth verification has a one-second fail-closed budget", func(t *testing.T) {
		body, err := json.Marshal(deauthDeletePayload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		mockTokens := &portstest.MockTokenStore{}
		mockDeauth := &portstest.MockPublisher{}
		mockStrava := &portstest.MockStravaClient{
			VerifyStatus: ports.GrantRevoked,
			VerifyDelay:  5 * time.Second,
		}
		handler := NewHandler(
			&portstest.MockPublisher{}, mockDeauth,
			&portstest.MockSecretProvider{SubscriptionID: testSubscriptionID},
			mockStrava, mockTokens, &portstest.MockConnectionResolver{}, portstest.NewAllowAllMockAllowlist(), gcplog.NewNoOpLogger(), testHandlerConfig(),
		)
		req := httptest.NewRequest(http.MethodPost, testWebhookPath, bytes.NewReader(body))
		req.Header.Set("Content-Type", contentTypeJSON)
		w := httptest.NewRecorder()
		started := time.Now()
		handler.RegisterRoutes().ServeHTTP(w, req)

		if w.Code != http.StatusInternalServerError {
			t.Errorf("status = %d, want 500", w.Code)
		}
		if elapsed := time.Since(started); elapsed >= 2*time.Second {
			t.Errorf("verification elapsed %s, want below Strava's 2s response budget", elapsed)
		}
		if deadline, ok := mockStrava.LastVerifyDeadline(); !ok || deadline.Sub(started) > deauthVerificationTimeout+100*time.Millisecond {
			t.Errorf("verification deadline = %v (set=%v), want within %s", deadline, ok, deauthVerificationTimeout)
		}
		if got := mockDeauth.PublishedCount(); got != 0 {
			t.Errorf("deauth publishes = %d after timeout, want 0", got)
		}
		if got := mockTokens.DeletedCount(); got != 0 {
			t.Errorf("DeleteTokens calls = %d after timeout, want 0", got)
		}
	})

	t.Run("Non-deauth athlete event is acknowledged without processing", func(t *testing.T) {
		mockTokens := &portstest.MockTokenStore{}
		tt := handleEventTestCase{
			method:      "POST",
			contentType: "application/json",
			payload: webhookproto.StravaWebhookJSON{
				AspectType:     "update",
				EventTime:      testEventTime,
				ObjectID:       testOwnerID,
				ObjectType:     "athlete",
				OwnerID:        testOwnerID,
				SubscriptionID: testSubscriptionID,
				Updates:        map[string]any{"profile": "updated"},
			},
			mockSubID:      testSubscriptionID,
			mockTokenStore: mockTokens,
			expectedStatus: http.StatusOK,
			expectedBody:   "acknowledged",
		}
		runHandleEventTest(t, &tt)

		if len(mockTokens.DeletedOwners) != 0 {
			t.Errorf("expected no DeleteTokens calls, got %v", mockTokens.DeletedOwners)
		}
	})
}

// TestHandler_OwnerCheck_StrayDoesNotCallStrava asserts the allowlist guard
// short-circuits before any Strava API call. This is the headline win of the
// guard: no Strava rate-limit budget consumed for stray webhooks.
func TestHandler_OwnerCheck_StrayDoesNotCallStrava(t *testing.T) {
	log := gcplog.NewNoOpLogger()
	mockStrava := &portstest.MockStravaClient{}
	mockPublisher := &portstest.MockPublisher{}
	mockAllowlist := &portstest.MockAllowlist{Allowed: false}

	handler := NewHandler(
		mockPublisher,
		&portstest.MockPublisher{},
		&portstest.MockSecretProvider{SubscriptionID: testSubscriptionID},
		mockStrava,
		&portstest.MockTokenStore{}, &portstest.MockConnectionResolver{},
		mockAllowlist,
		log,
		testHandlerConfig(),
	)
	router := handler.RegisterRoutes()

	payload, err := json.Marshal(webhookproto.StravaWebhookJSON{
		AspectType:     "create",
		ObjectType:     "activity",
		ObjectID:       testObjectID,
		OwnerID:        testOwnerID,
		EventTime:      testEventTime,
		SubscriptionID: testSubscriptionID,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest("POST", testWebhookPath, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if mockStrava.FetchedCount() != 0 {
		t.Errorf("Strava was called %d times, want 0 (stray should short-circuit)", mockStrava.FetchedCount())
	}
	if mockPublisher.PublishedCount() != 0 {
		t.Errorf("Publisher called %d times, want 0", mockPublisher.PublishedCount())
	}
	if mockAllowlist.CalledCount() != 1 {
		t.Errorf("Allowlist called %d times, want 1", mockAllowlist.CalledCount())
	}
	wantOwnerID := strconv.FormatInt(testOwnerID, 10)
	if len(mockAllowlist.CalledWith) != 1 || mockAllowlist.CalledWith[0] != wantOwnerID {
		t.Errorf("Allowlist.CalledWith = %v, want [%s]", mockAllowlist.CalledWith, wantOwnerID)
	}
}

// TestHandler_OwnerCheck_DeauthBypassesAllowlist asserts that athlete deauth
// events run regardless of allowlist membership: DeleteTokens + publish fire
// and IsAllowed is never called. This is an intentional design decision, not a
// missing guard — do NOT add an allowlist gate to handleAthleteEvent.
//
// Deauth is cleanup, and cleanup must cover athletes who are no longer
// allowlisted: someone who was allowlisted (has tokens + downstream data), is
// removed, and then deauthorizes must still be purged. Gating on current
// membership would strand that data. Deauthorizing a stray is also how we drain
// a zombie subscription, and a true stray has no tokens/data so the work is a
// harmless no-op. See the handleAthleteEvent doc comment.
func TestHandler_OwnerCheck_DeauthBypassesAllowlist(t *testing.T) {
	log := gcplog.NewNoOpLogger()
	mockTokens := &portstest.MockTokenStore{}
	mockDeauth := &portstest.MockPublisher{}
	denyingAllowlist := &portstest.MockAllowlist{Allowed: false}

	// Grant confirmed revoked: this test is about the allowlist bypass, not the
	// forged-deauth gate, so the deauth is genuine and must still clean up.
	handler := NewHandler(
		&portstest.MockPublisher{},
		mockDeauth,
		&portstest.MockSecretProvider{SubscriptionID: testSubscriptionID},
		&portstest.MockStravaClient{VerifyStatus: ports.GrantRevoked},
		mockTokens, &portstest.MockConnectionResolver{},
		denyingAllowlist,
		log,
		testHandlerConfig(),
	)
	router := handler.RegisterRoutes()

	payload, err := json.Marshal(webhookproto.StravaWebhookJSON{
		AspectType:     "update",
		ObjectType:     "athlete",
		ObjectID:       testOwnerID,
		OwnerID:        testOwnerID,
		EventTime:      testEventTime,
		SubscriptionID: testSubscriptionID,
		Updates:        map[string]any{"authorized": "false"},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest("POST", testWebhookPath, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if mockTokens.DeletedCount() != 1 {
		t.Errorf("DeleteTokens called %d times, want 1 (deauth must clean up regardless of allowlist)", mockTokens.DeletedCount())
	}
	if len(mockDeauth.Published) != 1 {
		t.Errorf("Deauth publisher called %d times, want 1", len(mockDeauth.Published))
	}
	if denyingAllowlist.CalledCount() != 0 {
		t.Errorf("Allowlist called %d times, want 0 (deauth must bypass)", denyingAllowlist.CalledCount())
	}
}

// TestHandler_OwnerCheck_CounterLabels asserts that recordOwnerCheck emits
// the right `result` label for each outcome. Without this, the labels could
// silently rename or typo and the orphan and auth_failed alerts (which key on
// the label value) would stop firing — invisibly.
//
// Uses an OTel manual reader so the test asserts what's actually flushed,
// not just that recordOwnerCheck was reached.
func TestHandler_OwnerCheck_CounterLabels(t *testing.T) {
	type tc struct {
		name         string
		allowlist    *portstest.MockAllowlist
		stravaErr    error
		wantResult   string
		wantStatus   int
		wantCode     string
		payloadBytes []byte
	}

	validBody := func(t *testing.T) []byte {
		t.Helper()
		body, err := json.Marshal(webhookproto.StravaWebhookJSON{
			AspectType:     "create",
			ObjectType:     "activity",
			ObjectID:       testObjectID,
			OwnerID:        testOwnerID,
			EventTime:      testEventTime,
			SubscriptionID: testSubscriptionID,
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return body
	}(t)

	cases := []tc{
		{
			name:         "allowed",
			allowlist:    portstest.NewAllowAllMockAllowlist(),
			wantResult:   "allowed",
			wantStatus:   http.StatusOK,
			payloadBytes: validBody,
		},
		{
			name:         "stray",
			allowlist:    &portstest.MockAllowlist{Allowed: false},
			wantResult:   "stray",
			wantStatus:   http.StatusOK,
			payloadBytes: validBody,
		},
		{
			name:         "orphan",
			allowlist:    portstest.NewAllowAllMockAllowlist(),
			stravaErr:    ports.ErrTokenNotFound,
			wantResult:   "orphan",
			wantStatus:   http.StatusOK,
			payloadBytes: validBody,
		},
		{
			name:         "error",
			allowlist:    &portstest.MockAllowlist{Err: errors.New("firestore unreachable")},
			wantResult:   "error",
			wantStatus:   http.StatusInternalServerError,
			payloadBytes: validBody,
		},
		{
			name:         "mapping disappeared during credential use",
			allowlist:    portstest.NewAllowAllMockAllowlist(),
			stravaErr:    fmt.Errorf("read credentials: %w", activityconnection.ErrNotFound),
			wantResult:   "error",
			wantStatus:   http.StatusInternalServerError,
			wantCode:     ErrCodeOwnershipCheckFailed,
			payloadBytes: validBody,
		},
		{
			name:         "mapping changed during refresh",
			allowlist:    portstest.NewAllowAllMockAllowlist(),
			stravaErr:    fmt.Errorf("refresh write: %w", activityconnection.ErrConflict),
			wantResult:   "error",
			wantStatus:   http.StatusInternalServerError,
			wantCode:     ErrCodeOwnershipCheckFailed,
			payloadBytes: validBody,
		},
		{
			name:         "refresh token rejected by Strava",
			allowlist:    portstest.NewAllowAllMockAllowlist(),
			stravaErr:    fmt.Errorf("%w: token refresh failed: %w", ports.ErrStravaAuthFailed, ports.ErrRefreshTokenRejected),
			wantResult:   "auth_failed",
			wantStatus:   http.StatusOK,
			payloadBytes: validBody,
		},
		{
			name:         "unauthorized after a successful refresh stays a fetch failure",
			allowlist:    portstest.NewAllowAllMockAllowlist(),
			stravaErr:    fmt.Errorf("%w: still unauthorized after token refresh", ports.ErrStravaAuthFailed),
			wantResult:   "allowed",
			wantStatus:   http.StatusInternalServerError,
			wantCode:     ErrCodeStravaFetchFailed,
			payloadBytes: validBody,
		},
		{
			name:         "unrelated fetch failure stays distinct",
			allowlist:    portstest.NewAllowAllMockAllowlist(),
			stravaErr:    errors.New("provider unavailable"),
			wantResult:   "allowed",
			wantStatus:   http.StatusInternalServerError,
			wantCode:     ErrCodeStravaFetchFailed,
			payloadBytes: validBody,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			meter := provider.Meter("test")
			counter, err := meter.Int64Counter("desirelines.io/webhook/owner_check")
			if err != nil {
				t.Fatalf("create counter: %v", err)
			}

			log := gcplog.NewNoOpLogger()
			handler := NewHandler(
				&portstest.MockPublisher{},
				&portstest.MockPublisher{},
				&portstest.MockSecretProvider{SubscriptionID: testSubscriptionID},
				&portstest.MockStravaClient{
					FetchResult: []byte(`{"id":12345}`),
					FetchErr:    c.stravaErr,
				},
				&portstest.MockTokenStore{}, &portstest.MockConnectionResolver{},
				c.allowlist,
				log,
				&HandlerConfig{OwnerCheckCounter: counter, WebhookCallbackCapability: testWebhookCapability},
			)
			router := handler.RegisterRoutes()

			req := httptest.NewRequest("POST", testWebhookPath, bytes.NewReader(c.payloadBytes))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != c.wantStatus {
				t.Errorf("status = %d, want %d (body: %s)", w.Code, c.wantStatus, w.Body.String())
			}
			if c.wantCode != "" {
				response := parseErrorResponse(w.Body.String())
				if response == nil || response.Code != c.wantCode {
					t.Fatalf("error response = %s, want %s", w.Body.String(), c.wantCode)
				}
			}

			var rm metricdata.ResourceMetrics
			if collectErr := reader.Collect(context.Background(), &rm); collectErr != nil {
				t.Fatalf("collect metrics: %v", collectErr)
			}

			results := ownerCheckResultLabels(rm)
			if len(results) != 1 {
				t.Fatalf("expected exactly 1 owner_check increment, got %d (%v)", len(results), results)
			}
			if results[0] != c.wantResult {
				t.Errorf("result label = %q, want %q", results[0], c.wantResult)
			}
		})
	}
}

// ownerCheckResultLabels collects the `result` label from each
// owner_check counter data point in the resource metrics, in the order
// they appear. Returns an empty slice if the counter was never recorded.
func ownerCheckResultLabels(rm metricdata.ResourceMetrics) []string {
	var out []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "desirelines.io/webhook/owner_check" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				if v, exists := dp.Attributes.Value("result"); exists {
					out = append(out, v.AsString())
				}
			}
		}
	}
	return out
}

func TestHandler_EventAgeHistogram(t *testing.T) {
	now := time.Date(2026, time.August, 13, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name          string
		body          func(t *testing.T) []byte
		secretSubID   int32
		wantStatus    int
		wantDirection string
		wantSeconds   float64
		wantMetric    bool
	}{
		{
			name:          "past event records delivery age",
			body:          eventAgeTestBody(now.Unix() - 45),
			secretSubID:   testSubscriptionID,
			wantStatus:    http.StatusOK,
			wantDirection: eventTimePast,
			wantSeconds:   45,
			wantMetric:    true,
		},
		{
			name:          "equal timestamp belongs to past direction",
			body:          eventAgeTestBody(now.Unix()),
			secretSubID:   testSubscriptionID,
			wantStatus:    http.StatusOK,
			wantDirection: eventTimePast,
			wantSeconds:   0,
			wantMetric:    true,
		},
		{
			name:          "future event records clock skew",
			body:          eventAgeTestBody(now.Unix() + 12),
			secretSubID:   testSubscriptionID,
			wantStatus:    http.StatusOK,
			wantDirection: eventTimeFuture,
			wantSeconds:   12,
			wantMetric:    true,
		},
		{
			name:        "subscription mismatch is not observed",
			body:        eventAgeTestBody(now.Unix() - 45),
			secretSubID: 999,
			wantStatus:  http.StatusUnauthorized,
		},
		{
			name: "invalid json is not observed",
			body: func(t *testing.T) []byte {
				t.Helper()
				return []byte(`{"object_type"`)
			},
			secretSubID: testSubscriptionID,
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "invalid schema is not observed",
			body:        eventAgeTestBody(0),
			secretSubID: testSubscriptionID,
			wantStatus:  http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			meter := provider.Meter("test")
			histogram, err := meter.Float64Histogram(
				"desirelines.io/webhook/event_age",
				metric.WithUnit("s"),
			)
			if err != nil {
				t.Fatalf("create histogram: %v", err)
			}

			handler := NewHandler(
				&portstest.MockPublisher{},
				&portstest.MockPublisher{},
				&portstest.MockSecretProvider{SubscriptionID: tt.secretSubID},
				&portstest.MockStravaClient{},
				&portstest.MockTokenStore{}, &portstest.MockConnectionResolver{},
				portstest.NewAllowAllMockAllowlist(),
				gcplog.NewNoOpLogger(),
				&HandlerConfig{
					EventAgeHistogram:         histogram,
					Now:                       func() time.Time { return now },
					WebhookCallbackCapability: testWebhookCapability,
				},
			)

			req := httptest.NewRequest(http.MethodPost, testWebhookPath, bytes.NewReader(tt.body(t)))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.RegisterRoutes().ServeHTTP(w, req)
			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", w.Code, tt.wantStatus, w.Body.String())
			}

			var rm metricdata.ResourceMetrics
			if collectErr := reader.Collect(context.Background(), &rm); collectErr != nil {
				t.Fatalf("collect metrics: %v", collectErr)
			}
			measurements := eventAgeMeasurements(rm)
			if !tt.wantMetric {
				if len(measurements) != 0 {
					t.Fatalf("event_age measurements = %v, want none", measurements)
				}
				return
			}
			if len(measurements) != 1 {
				t.Fatalf("event_age measurement count = %d, want 1 (%v)", len(measurements), measurements)
			}
			got := measurements[0]
			if got.count != 1 || got.sum != tt.wantSeconds {
				t.Errorf("event_age = count %d sum %.3f, want count 1 sum %.3f", got.count, got.sum, tt.wantSeconds)
			}
			if got.direction != tt.wantDirection {
				t.Errorf("direction = %q, want %q", got.direction, tt.wantDirection)
			}
			if got.aspectType != "create" || got.objectType != "athlete" {
				t.Errorf("labels = aspect_type %q object_type %q, want create/athlete", got.aspectType, got.objectType)
			}
		})
	}
}

func eventAgeTestBody(eventTime int64) func(t *testing.T) []byte {
	return func(t *testing.T) []byte {
		t.Helper()
		body, err := json.Marshal(webhookproto.StravaWebhookJSON{
			AspectType:     "create",
			ObjectType:     "athlete",
			ObjectID:       testOwnerID,
			OwnerID:        testOwnerID,
			EventTime:      eventTime,
			SubscriptionID: testSubscriptionID,
		})
		if err != nil {
			t.Fatalf("marshal webhook: %v", err)
		}
		return body
	}
}

type eventAgeMeasurement struct {
	count                 uint64
	sum                   float64
	direction, aspectType string
	objectType            string
}

func eventAgeMeasurements(rm metricdata.ResourceMetrics) []eventAgeMeasurement {
	var out []eventAgeMeasurement
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "desirelines.io/webhook/event_age" {
				continue
			}
			histogram, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				continue
			}
			for _, dp := range histogram.DataPoints {
				measurement := eventAgeMeasurement{count: dp.Count, sum: dp.Sum}
				if value, exists := dp.Attributes.Value("direction"); exists {
					measurement.direction = value.AsString()
				}
				if value, exists := dp.Attributes.Value("aspect_type"); exists {
					measurement.aspectType = value.AsString()
				}
				if value, exists := dp.Attributes.Value("object_type"); exists {
					measurement.objectType = value.AsString()
				}
				out = append(out, measurement)
			}
		}
	}
	return out
}

func TestHandler_EnrichmentBehavior_Create(t *testing.T) {
	log := gcplog.NewNoOpLogger()
	rawActivity := []byte(`{"id":12345,"name":"Morning Run","distance":5000}`)
	mockStrava := &portstest.MockStravaClient{FetchResult: rawActivity}
	mockPublisher := &portstest.MockPublisher{}

	handler := NewHandler(mockPublisher, &portstest.MockPublisher{}, &portstest.MockSecretProvider{SubscriptionID: testSubscriptionID}, mockStrava, &portstest.MockTokenStore{}, &portstest.MockConnectionResolver{}, portstest.NewAllowAllMockAllowlist(), log, testHandlerConfig())
	router := handler.RegisterRoutes()

	payload, marshalErr := json.Marshal(webhookproto.StravaWebhookJSON{
		AspectType:     "create",
		ObjectType:     "activity",
		ObjectID:       testObjectID,
		OwnerID:        testOwnerID,
		EventTime:      testEventTime,
		SubscriptionID: testSubscriptionID,
	})
	if marshalErr != nil {
		t.Fatalf("Failed to marshal payload: %v", marshalErr)
	}

	req := httptest.NewRequest("POST", testWebhookPath, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}

	if len(mockPublisher.Published) != 1 {
		t.Fatalf("expected 1 published event, got %d", len(mockPublisher.Published))
	}

	enriched := mockPublisher.Published[0]
	if enriched.RawActivity == nil {
		t.Fatal("expected raw_activity to be set for CREATE event")
	}
	if !bytes.Equal(enriched.RawActivity, rawActivity) {
		t.Errorf("raw_activity = %s, want %s", string(enriched.RawActivity), string(rawActivity))
	}

	// Verify Strava client was called
	if len(mockStrava.FetchedIDs) != 1 || mockStrava.FetchedIDs[0] != testObjectID {
		t.Errorf("expected Strava fetch for activity %d, got %v", testObjectID, mockStrava.FetchedIDs)
	}
}

// A title-only UPDATE carries no sport change, so the dispatcher does not
// re-fetch — it publishes the bare event.
func TestHandler_EnrichmentBehavior_Update_TitleOnly(t *testing.T) {
	log := gcplog.NewNoOpLogger()
	mockStrava := &portstest.MockStravaClient{}
	mockPublisher := &portstest.MockPublisher{}

	handler := NewHandler(mockPublisher, &portstest.MockPublisher{}, &portstest.MockSecretProvider{SubscriptionID: testSubscriptionID}, mockStrava, &portstest.MockTokenStore{}, &portstest.MockConnectionResolver{}, portstest.NewAllowAllMockAllowlist(), log, testHandlerConfig())
	router := handler.RegisterRoutes()

	payload, marshalErr := json.Marshal(webhookproto.StravaWebhookJSON{
		AspectType:     "update",
		ObjectType:     "activity",
		ObjectID:       testObjectID,
		OwnerID:        testOwnerID,
		EventTime:      testEventTime,
		SubscriptionID: testSubscriptionID,
		Updates:        map[string]any{"title": "New Title"},
	})
	if marshalErr != nil {
		t.Fatalf("Failed to marshal payload: %v", marshalErr)
	}

	req := httptest.NewRequest("POST", testWebhookPath, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}

	enriched := mockPublisher.Published[0]
	if enriched.RawActivity != nil {
		t.Error("expected no raw_activity for title-only UPDATE event")
	}

	// Verify Strava client was NOT called
	if len(mockStrava.FetchedIDs) != 0 {
		t.Errorf("expected no Strava fetch for title-only UPDATE, got %v", mockStrava.FetchedIDs)
	}
}

// A type-change UPDATE must re-fetch the activity so the granular sport_type
// (which Strava omits from the webhook) reaches downstream as raw_activity.
func TestHandler_EnrichmentBehavior_Update_TypeChange(t *testing.T) {
	log := gcplog.NewNoOpLogger()
	rawActivity := []byte(`{"id":12345,"name":"Morning Ride","sport_type":"MountainBikeRide"}`)
	mockStrava := &portstest.MockStravaClient{FetchResult: rawActivity}
	mockPublisher := &portstest.MockPublisher{}

	handler := NewHandler(mockPublisher, &portstest.MockPublisher{}, &portstest.MockSecretProvider{SubscriptionID: testSubscriptionID}, mockStrava, &portstest.MockTokenStore{}, &portstest.MockConnectionResolver{}, portstest.NewAllowAllMockAllowlist(), log, testHandlerConfig())
	router := handler.RegisterRoutes()

	payload, marshalErr := json.Marshal(webhookproto.StravaWebhookJSON{
		AspectType:     "update",
		ObjectType:     "activity",
		ObjectID:       testObjectID,
		OwnerID:        testOwnerID,
		EventTime:      testEventTime,
		SubscriptionID: testSubscriptionID,
		Updates:        map[string]any{"type": "Ride"},
	})
	if marshalErr != nil {
		t.Fatalf("Failed to marshal payload: %v", marshalErr)
	}

	req := httptest.NewRequest("POST", testWebhookPath, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}

	enriched := mockPublisher.Published[0]
	if enriched.RawActivity == nil {
		t.Fatal("expected raw_activity to be set for type-change UPDATE event")
	}
	if !bytes.Equal(enriched.RawActivity, rawActivity) {
		t.Errorf("raw_activity = %s, want %s", string(enriched.RawActivity), string(rawActivity))
	}

	// Verify Strava client WAS called for the changed activity.
	if len(mockStrava.FetchedIDs) != 1 || mockStrava.FetchedIDs[0] != testObjectID {
		t.Errorf("expected Strava fetch for activity %d, got %v", testObjectID, mockStrava.FetchedIDs)
	}
}

// A type-change UPDATE whose activity was deleted before the fetch publishes a
// bare event (no raw_activity); downstream then degrades to a no-clobber
// metadata update rather than failing.
func TestHandler_EnrichmentBehavior_Update_TypeChange_ActivityGone(t *testing.T) {
	log := gcplog.NewNoOpLogger()
	mockStrava := &portstest.MockStravaClient{FetchErr: ports.ErrActivityNotFound}
	mockPublisher := &portstest.MockPublisher{}

	handler := NewHandler(mockPublisher, &portstest.MockPublisher{}, &portstest.MockSecretProvider{SubscriptionID: testSubscriptionID}, mockStrava, &portstest.MockTokenStore{}, &portstest.MockConnectionResolver{}, portstest.NewAllowAllMockAllowlist(), log, testHandlerConfig())
	router := handler.RegisterRoutes()

	payload, marshalErr := json.Marshal(webhookproto.StravaWebhookJSON{
		AspectType:     "update",
		ObjectType:     "activity",
		ObjectID:       testObjectID,
		OwnerID:        testOwnerID,
		EventTime:      testEventTime,
		SubscriptionID: testSubscriptionID,
		Updates:        map[string]any{"type": "Ride"},
	})
	if marshalErr != nil {
		t.Fatalf("Failed to marshal payload: %v", marshalErr)
	}

	req := httptest.NewRequest("POST", testWebhookPath, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	if len(mockPublisher.Published) != 1 {
		t.Fatalf("expected 1 published event, got %d", len(mockPublisher.Published))
	}
	if mockPublisher.Published[0].RawActivity != nil {
		t.Error("expected no raw_activity when the activity was already deleted")
	}
	// The fetch was still attempted before falling back to a bare publish.
	if len(mockStrava.FetchedIDs) != 1 {
		t.Errorf("expected one Strava fetch attempt, got %v", mockStrava.FetchedIDs)
	}
}

// TestShouldFetchActivity exhaustively covers the re-fetch gate: CREATE and
// type-change UPDATE need the full activity; everything else does not.
func TestShouldFetchActivity(t *testing.T) {
	strptr := func(s string) *string { return &s }
	cases := []struct {
		name  string
		event *generated.WebhookEvent
		want  bool
	}{
		{
			name:  "create always fetches",
			event: &generated.WebhookEvent{AspectType: generated.AspectType_ASPECT_TYPE_CREATE},
			want:  true,
		},
		{
			name: "update with type change fetches",
			event: &generated.WebhookEvent{
				AspectType: generated.AspectType_ASPECT_TYPE_UPDATE,
				Updates:    &generated.ActivityUpdates{Type: strptr("Ride")},
			},
			want: true,
		},
		{
			name: "update title-only does not fetch",
			event: &generated.WebhookEvent{
				AspectType: generated.AspectType_ASPECT_TYPE_UPDATE,
				Updates:    &generated.ActivityUpdates{Title: strptr("New title")},
			},
			want: false,
		},
		{
			name:  "update with nil updates does not fetch",
			event: &generated.WebhookEvent{AspectType: generated.AspectType_ASPECT_TYPE_UPDATE},
			want:  false,
		},
		{
			name:  "delete does not fetch",
			event: &generated.WebhookEvent{AspectType: generated.AspectType_ASPECT_TYPE_DELETE},
			want:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldFetchActivity(tc.event); got != tc.want {
				t.Errorf("shouldFetchActivity() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHandler_EnrichmentBehavior_Delete(t *testing.T) {
	log := gcplog.NewNoOpLogger()
	mockStrava := &portstest.MockStravaClient{}
	mockPublisher := &portstest.MockPublisher{}

	handler := NewHandler(mockPublisher, &portstest.MockPublisher{}, &portstest.MockSecretProvider{SubscriptionID: testSubscriptionID}, mockStrava, &portstest.MockTokenStore{}, &portstest.MockConnectionResolver{}, portstest.NewAllowAllMockAllowlist(), log, testHandlerConfig())
	router := handler.RegisterRoutes()

	payload, marshalErr := json.Marshal(webhookproto.StravaWebhookJSON{
		AspectType:     "delete",
		ObjectType:     "activity",
		ObjectID:       testObjectID,
		OwnerID:        testOwnerID,
		EventTime:      testEventTime,
		SubscriptionID: testSubscriptionID,
	})
	if marshalErr != nil {
		t.Fatalf("Failed to marshal payload: %v", marshalErr)
	}

	req := httptest.NewRequest("POST", testWebhookPath, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}

	enriched := mockPublisher.Published[0]
	if enriched.RawActivity != nil {
		t.Error("expected no raw_activity for DELETE event")
	}

	if len(mockStrava.FetchedIDs) != 0 {
		t.Errorf("expected no Strava fetch for DELETE, got %v", mockStrava.FetchedIDs)
	}
}

func TestNewHandler_WithConfig(t *testing.T) {
	log := gcplog.NewNoOpLogger()
	mockPublisher := &portstest.MockPublisher{}
	mockSecrets := &portstest.MockSecretProvider{SubscriptionID: testSubscriptionID}
	mockStrava := &portstest.MockStravaClient{}
	mockTokens := &portstest.MockTokenStore{}

	// Create handler with a very small MaxRequestBodySize
	cfg := &HandlerConfig{MaxRequestBodySize: 512, WebhookCallbackCapability: testWebhookCapability}
	handler := NewHandler(mockPublisher, &portstest.MockPublisher{}, mockSecrets, mockStrava, mockTokens, &portstest.MockConnectionResolver{}, portstest.NewAllowAllMockAllowlist(), log, cfg)
	router := handler.RegisterRoutes()

	// Build a valid JSON payload that exceeds 512 bytes
	payload := webhookproto.StravaWebhookJSON{
		AspectType:     "create",
		EventTime:      testEventTime,
		ObjectID:       testObjectID,
		ObjectType:     "activity",
		OwnerID:        testOwnerID,
		SubscriptionID: testSubscriptionID,
		Updates:        map[string]any{"padding": strings.Repeat("x", 600)},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("Failed to marshal payload: %v", err)
	}
	if int64(len(body)) <= 512 {
		t.Fatalf("Test payload must exceed 512 bytes, got %d", len(body))
	}

	req := httptest.NewRequest("POST", testWebhookPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d (body: %s)", http.StatusBadRequest, w.Code, w.Body.String())
	}
	errResp := parseErrorResponse(w.Body.String())
	if errResp == nil {
		t.Fatalf("expected JSON error response, got non-JSON: %q", w.Body.String())
	} else if errResp.Code != ErrCodeReadFailed {
		t.Errorf("expected error code %q, got %q", ErrCodeReadFailed, errResp.Code)
	}
}

// Test health endpoints
func TestHandler_Health(t *testing.T) {
	log := gcplog.NewNoOpLogger()
	handler := NewHandler(&portstest.MockPublisher{}, &portstest.MockPublisher{}, &portstest.MockSecretProvider{}, &portstest.MockStravaClient{}, &portstest.MockTokenStore{}, &portstest.MockConnectionResolver{}, portstest.NewAllowAllMockAllowlist(), log, testHandlerConfig())
	router := handler.RegisterRoutes()

	tests := []struct {
		name           string
		method         string
		path           string
		expectedStatus int
	}{
		{
			name:           "HEAD / returns 200",
			method:         "HEAD",
			path:           "/",
			expectedStatus: http.StatusOK,
		},
		{
			name:           "GET /health returns 200",
			method:         "GET",
			path:           "/health",
			expectedStatus: http.StatusOK,
		},
		{
			name:           "GET / returns 405 (only HEAD is registered)",
			method:         "GET",
			path:           "/",
			expectedStatus: http.StatusMethodNotAllowed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != tt.expectedStatus {
				t.Errorf("expected status %d, got %d", tt.expectedStatus, w.Code)
			}
		})
	}
}

func TestStampWebhookIDsOnSpan(t *testing.T) {
	// Pins down the type-aware stamping rule: athlete_id is always meaningful
	// (OwnerId is always the Strava athlete ID), but the activity's Strava ID
	// (external_id) is ONLY meaningful when the event is OBJECT_TYPE_ACTIVITY.
	// For athlete/deauth events, ObjectId == OwnerId, so stamping it as an
	// activity would silently misclassify the trace.
	tests := []struct {
		name           string
		objectType     generated.ObjectType
		objectID       int64
		ownerID        int64
		wantActivityID int64 // 0 means "must NOT be set"
		wantAthleteID  int64
	}{
		{
			name:           "activity event stamps both ids",
			objectType:     generated.ObjectType_OBJECT_TYPE_ACTIVITY,
			objectID:       1234567890,
			ownerID:        98765,
			wantActivityID: 1234567890,
			wantAthleteID:  98765,
		},
		{
			name:           "athlete event stamps only athlete_id",
			objectType:     generated.ObjectType_OBJECT_TYPE_ATHLETE,
			objectID:       98765, // Strava sends athlete_id as ObjectId for athlete events
			ownerID:        98765,
			wantActivityID: 0, // must not be present on the span
			wantAthleteID:  98765,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
			ctx, span := tp.Tracer("test").Start(context.Background(), "test")

			stampWebhookIDsOnSpan(ctx, &generated.WebhookEvent{
				ObjectType: tt.objectType,
				ObjectId:   tt.objectID,
				OwnerId:    tt.ownerID,
			})
			span.End()

			ended := sr.Ended()
			if len(ended) != 1 {
				t.Fatalf("expected 1 ended span, got %d", len(ended))
			}
			attrs := ended[0].Attributes()

			var gotActivityID, gotAthleteID int64
			var sawActivityAttr bool
			var gotSource string
			for _, a := range attrs {
				switch string(a.Key) {
				case "desirelines.external_id":
					sawActivityAttr = true
					gotActivityID = a.Value.AsInt64()
				case "desirelines.source":
					gotSource = a.Value.AsString()
				case "desirelines.activity_id":
					t.Errorf("desirelines.activity_id set on a webhook span; it names the desirelines ID")
				case "desirelines.athlete_id":
					gotAthleteID = a.Value.AsInt64()
				}
			}

			if tt.wantActivityID == 0 {
				if sawActivityAttr {
					t.Errorf("desirelines.external_id set to %d on %v event; should be omitted", gotActivityID, tt.objectType)
				}
				if gotSource != "" {
					t.Errorf("desirelines.source = %q on %v event; should be omitted", gotSource, tt.objectType)
				}
			} else {
				if !sawActivityAttr || gotActivityID != tt.wantActivityID {
					t.Errorf("desirelines.external_id = %d (set=%v), want %d", gotActivityID, sawActivityAttr, tt.wantActivityID)
				}
				if gotSource != "strava" {
					t.Errorf("desirelines.source = %q, want strava", gotSource)
				}
			}
			if gotAthleteID != tt.wantAthleteID {
				t.Errorf("desirelines.athlete_id = %d, want %d", gotAthleteID, tt.wantAthleteID)
			}
		})
	}
}

func TestStampWebhookIDsOnSpan_NoActiveSpanIsNoOp(t *testing.T) {
	// Defensive: must not panic when called with a context that has no span.
	stampWebhookIDsOnSpan(context.Background(), &generated.WebhookEvent{
		ObjectType: generated.ObjectType_OBJECT_TYPE_ACTIVITY,
		ObjectId:   1,
		OwnerId:    2,
	})
}

func endedSpanNames(sr *tracetest.SpanRecorder) []string {
	ended := sr.Ended()
	n := make([]string, 0, len(ended))
	for _, s := range ended {
		n = append(n, s.Name())
	}
	return n
}

func spanAttrStr(s sdktrace.ReadOnlySpan, k string) (string, bool) {
	for _, a := range s.Attributes() {
		if string(a.Key) == k {
			return a.Value.AsString(), true
		}
	}
	return "", false
}

func spanAttrInt(s sdktrace.ReadOnlySpan, k string) (int64, bool) {
	for _, a := range s.Attributes() {
		if string(a.Key) == k {
			return a.Value.AsInt64(), true
		}
	}
	return 0, false
}

func spanAttrBool(s sdktrace.ReadOnlySpan, k string) (bool, bool) {
	for _, a := range s.Attributes() {
		if string(a.Key) == k {
			return a.Value.AsBool(), true
		}
	}
	return false, false
}

// TestHandler_WebhookValidationSpans covers Finding 3: the pre-routing
// validation steps each emit a descriptive child span with attributes.
func TestHandler_WebhookValidationSpans(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

	handler := NewHandler(
		&portstest.MockPublisher{},
		&portstest.MockPublisher{},
		&portstest.MockSecretProvider{SubscriptionID: testSubscriptionID},
		&portstest.MockStravaClient{},
		&portstest.MockTokenStore{}, &portstest.MockConnectionResolver{},
		&portstest.MockAllowlist{Allowed: true},
		gcplog.NewNoOpLogger(),
		&HandlerConfig{Tracer: tp.Tracer("test"), WebhookCallbackCapability: testWebhookCapability},
	)
	router := handler.RegisterRoutes()

	payload, err := json.Marshal(webhookproto.StravaWebhookJSON{
		AspectType:     "create",
		ObjectType:     "activity",
		ObjectID:       testObjectID,
		OwnerID:        testOwnerID,
		EventTime:      testEventTime,
		SubscriptionID: testSubscriptionID,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest("POST", testWebhookPath, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code < 200 || w.Code >= 300 {
		t.Fatalf("status = %d, want 2xx", w.Code)
	}

	spans := make(map[string]sdktrace.ReadOnlySpan)
	for _, s := range sr.Ended() {
		spans[s.Name()] = s
	}
	for _, name := range []string{
		"dispatcher.webhook.validate_body",
		"dispatcher.webhook.parse",
		"dispatcher.webhook.check_subscription_id",
	} {
		if _, ok := spans[name]; !ok {
			t.Fatalf("missing span %q (got %v)", name, endedSpanNames(sr))
		}
	}

	if v, ok := spanAttrInt(spans["dispatcher.webhook.validate_body"], "desirelines.body_size_bytes"); !ok || v <= 0 {
		t.Errorf("validate_body desirelines.body_size_bytes = %d (set=%v), want > 0", v, ok)
	}
	if v, ok := spanAttrStr(spans["dispatcher.webhook.parse"], "desirelines.aspect_type"); !ok || v != generated.AspectType_ASPECT_TYPE_CREATE.String() {
		t.Errorf("parse desirelines.aspect_type = %q (set=%v), want %q", v, ok, generated.AspectType_ASPECT_TYPE_CREATE.String())
	}
	if v, ok := spanAttrStr(spans["dispatcher.webhook.parse"], "desirelines.object_type"); !ok || v != generated.ObjectType_OBJECT_TYPE_ACTIVITY.String() {
		t.Errorf("parse desirelines.object_type = %q (set=%v), want %q", v, ok, generated.ObjectType_OBJECT_TYPE_ACTIVITY.String())
	}
	if v, ok := spanAttrBool(spans["dispatcher.webhook.check_subscription_id"], "desirelines.subscription_match"); !ok || !v {
		t.Errorf("check_subscription_id desirelines.subscription_match = %v (set=%v), want true", v, ok)
	}
}

// TestHandler_SubscriptionMismatchSpanCarriesAthleteID verifies that
// `stampWebhookIDsOnSpan` runs before the subscription-id authorization
// check, so 401 traces remain correlatable by athlete in Cloud Trace.
func TestHandler_SubscriptionMismatchSpanCarriesAthleteID(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	tracer := tp.Tracer("test")

	handler := NewHandler(
		&portstest.MockPublisher{},
		&portstest.MockPublisher{},
		// Configured subscription ID DIFFERS from the payload's, so the
		// check_subscription_id step rejects the request as 401.
		&portstest.MockSecretProvider{SubscriptionID: testSubscriptionID + 1},
		&portstest.MockStravaClient{},
		&portstest.MockTokenStore{},
		&portstest.MockConnectionResolver{},
		&portstest.MockAllowlist{Allowed: true},
		gcplog.NewNoOpLogger(),
		&HandlerConfig{Tracer: tracer, WebhookCallbackCapability: testWebhookCapability},
	)
	router := handler.RegisterRoutes()

	payload, err := json.Marshal(webhookproto.StravaWebhookJSON{
		AspectType:     "create",
		ObjectType:     "activity",
		ObjectID:       testObjectID,
		OwnerID:        testOwnerID,
		EventTime:      testEventTime,
		SubscriptionID: testSubscriptionID,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// Server span the production path gets from otelhttp.NewHandler.
	// Stamping operates on the active span in ctx; without this, the
	// stamps land on a no-op span and the test can't observe them.
	ctx, parentSpan := tracer.Start(context.Background(), "dispatcher.handle_event")
	req := httptest.NewRequest("POST", testWebhookPath, bytes.NewReader(payload)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	parentSpan.End()

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}

	var parent sdktrace.ReadOnlySpan
	for _, s := range sr.Ended() {
		if s.Name() == "dispatcher.handle_event" {
			parent = s
			break
		}
	}
	if parent == nil {
		t.Fatalf("parent span not found in %v", endedSpanNames(sr))
	}

	if v, ok := spanAttrInt(parent, "desirelines.athlete_id"); !ok || v != testOwnerID {
		t.Errorf("desirelines.athlete_id = %d (set=%v), want %d — stamp must run before subscription-id check", v, ok, testOwnerID)
	}
	if v, ok := spanAttrInt(parent, "desirelines.external_id"); !ok || v != testObjectID {
		t.Errorf("desirelines.external_id = %d (set=%v), want %d", v, ok, testObjectID)
	}
}
