package httpadapter

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/dispatcher/ports/portstest"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	"github.com/andy-esch/desirelines/packages/shared/ratelimit"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const testWebhookCapability = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// testWebhookPath is the only route that reaches the handler: the plain
// /webhook callback is retired, so every test that means "deliver a webhook"
// must carry the capability.
const testWebhookPath = "/webhook/" + testWebhookCapability

// testHandlerConfig supplies the capability that RegisterRoutes now requires.
// Tests that previously passed a nil HandlerConfig relied on the plain route.
func testHandlerConfig() *HandlerConfig {
	return &HandlerConfig{WebhookCallbackCapability: testWebhookCapability}
}

func newCallbackCapabilityHandler(t *testing.T, capability string, mutate func(*HandlerConfig)) *Handler {
	t.Helper()
	cfg := &HandlerConfig{
		WebhookCallbackCapability: capability,
	}
	if mutate != nil {
		mutate(cfg)
	}
	return NewHandler(
		&portstest.MockPublisher{},
		&portstest.MockPublisher{},
		&portstest.MockSecretProvider{VerifyToken: "verify-token", SubscriptionID: testSubscriptionID},
		&portstest.MockStravaClient{},
		&portstest.MockTokenStore{}, &portstest.MockConnectionResolver{},
		portstest.NewAllowAllMockAllowlist(),
		gcplog.NewNoOpLogger(),
		cfg,
	)
}

func verificationRequest(path string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	q := req.URL.Query()
	q.Set("hub.mode", "subscribe")
	q.Set("hub.challenge", "challenge")
	q.Set("hub.verify_token", "verify-token")
	req.URL.RawQuery = q.Encode()
	return req
}

// The plain /webhook route is retired. These cases pin that it is gone and that
// only an exact capability reaches the handler — the invariant the migration
// modes existed to arrive at.
func TestWebhookCallbackCapability_Routes(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		wantStatus int
	}{
		{"retired plain route is not served", "/webhook", http.StatusNotFound},
		{"capability route is served", "/webhook/" + testWebhookCapability, http.StatusOK},
		{"wrong capability is rejected", "/webhook/" + strings.Repeat("1", 64), http.StatusNotFound},
		{"empty capability segment is rejected", "/webhook/", http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newCallbackCapabilityHandler(t, testWebhookCapability, nil)
			w := httptest.NewRecorder()
			h.RegisterRoutes().ServeHTTP(w, verificationRequest(tt.path))
			if w.Code != tt.wantStatus {
				t.Errorf("GET %s = %d, want %d; body=%q", tt.path, w.Code, tt.wantStatus, w.Body.String())
			}
		})
	}
}

func TestWebhookCallbackCapability_ValidPostReachesExistingValidation(t *testing.T) {
	h := newCallbackCapabilityHandler(t, testWebhookCapability, nil)

	for _, tc := range []struct {
		name           string
		subscriptionID int
		wantStatus     int
	}{
		{"correct subscription reaches handler", testSubscriptionID, http.StatusOK},
		{"wrong subscription is still rejected", testSubscriptionID + 1, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(
				`{"aspect_type":"create","object_type":"athlete","object_id":1,"owner_id":9,"event_time":1,"subscription_id":%d}`,
				tc.subscriptionID,
			)
			req := httptest.NewRequest(http.MethodPost, "/webhook/"+testWebhookCapability, strings.NewReader(body))
			req.Header.Set("Content-Type", contentTypeJSON)
			w := httptest.NewRecorder()
			h.RegisterRoutes().ServeHTTP(w, req)
			if w.Code != tc.wantStatus {
				t.Errorf("POST capability route = %d, want %d; body=%q", w.Code, tc.wantStatus, w.Body.String())
			}
		})
	}
}

func TestWebhookCallbackCapability_InvalidCandidatesAreUniformAndUnread(t *testing.T) {
	h := newCallbackCapabilityHandler(t, testWebhookCapability, nil)
	instrumented := false
	router := h.RegisterRoutesInstrumented(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			instrumented = true
			next.ServeHTTP(w, r)
		})
	})
	wantBody := "404 page not found\n"

	paths := []string{
		"/webhook",
		"/webhook/",
		"/webhook/short",
		"/webhook/" + strings.Repeat("A", 64),
		"/webhook/" + strings.Repeat("g", 64),
		"/webhook/" + strings.Repeat("1", 65),
		"/webhook/%2f" + strings.Repeat("1", 62),
		"/webhook/%61" + testWebhookCapability[1:],
		"/webhook/" + strings.Repeat("1", 64) + "/extra",
		"/webhook%2F" + testWebhookCapability,
		"/webhook%252F" + testWebhookCapability,
		"/webhooks/" + testWebhookCapability,
	}

	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			instrumented = false
			body := &trackingBody{}
			req := httptest.NewRequest(http.MethodPost, path, nil)
			req.Body = body
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusNotFound || w.Body.String() != wantBody {
				t.Errorf("response = (%d, %q), want uniform (404, %q)", w.Code, w.Body.String(), wantBody)
			}
			if body.read {
				t.Error("invalid capability caused the request body to be read")
			}
			if instrumented {
				t.Error("invalid capability reached HTTP instrumentation")
			}
		})
	}
}

func TestWebhookCallbackCapability_RejectionMatchesOrdinaryNotFoundResponse(t *testing.T) {
	capabilityHandler := newCallbackCapabilityHandler(t, testWebhookCapability, nil)

	// A wrong capability, the retired plain route, and an unrelated path must be
	// byte-identical, so a prober cannot tell which of the three they hit.
	responses := make([]*httptest.ResponseRecorder, 0, 3)
	for _, tc := range []struct {
		router http.Handler
		path   string
	}{
		{capabilityHandler.RegisterRoutes(), "/webhook/" + strings.Repeat("1", 64)},
		{capabilityHandler.RegisterRoutes(), "/not-found"},
		{capabilityHandler.RegisterRoutes(), "/webhook"},
	} {
		w := httptest.NewRecorder()
		tc.router.ServeHTTP(w, verificationRequest(tc.path))
		responses = append(responses, w)
	}

	want := responses[0]
	for i, got := range responses[1:] {
		if got.Code != want.Code || got.Body.String() != want.Body.String() || !reflect.DeepEqual(got.Header(), want.Header()) {
			t.Errorf("response %d = (%d, %q, %v), want (%d, %q, %v)",
				i+1, got.Code, got.Body.String(), got.Header(), want.Code, want.Body.String(), want.Header())
		}
	}
}

func TestWebhookCallbackCapability_NonCanonicalCredentialPathsNeverExposeCredentialToTelemetry(t *testing.T) {
	encodedCapability := percentEncodeASCII(testWebhookCapability)
	targets := []string{
		"//webhook/" + testWebhookCapability,
		"/./webhook/" + testWebhookCapability,
		"/WEBHOOK/" + testWebhookCapability,
		"/%77ebhook/" + testWebhookCapability,
		"/webhook/" + testWebhookCapability + "%00",
		"/webhook/" + testWebhookCapability + ";x",
		"/webhook/" + testWebhookCapability + ".json",
		"/unrelated/" + testWebhookCapability,
		"/unrelated/" + encodedCapability,
		"/unrelated/" + strings.ReplaceAll(encodedCapability, "%", "%25"),
	}

	logger, capture := gcplog.NewCaptureLogger()
	h := NewHandler(
		&portstest.MockPublisher{},
		&portstest.MockPublisher{},
		&portstest.MockSecretProvider{VerifyToken: "verify-token", SubscriptionID: testSubscriptionID},
		&portstest.MockStravaClient{},
		&portstest.MockTokenStore{}, &portstest.MockConnectionResolver{},
		portstest.NewAllowAllMockAllowlist(),
		logger,
		&HandlerConfig{
			WebhookCallbackCapability: testWebhookCapability,
		},
	)

	instrumentPath := ""
	router := h.RegisterRoutesInstrumented(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			instrumentPath = r.URL.Path
			next.ServeHTTP(w, r)
		})
	})

	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			instrumentPath = ""
			w := httptest.NewRecorder()
			router.ServeHTTP(w, verificationRequest(target))
			if w.Code != http.StatusNotFound || w.Body.String() != "404 page not found\n" {
				t.Errorf("response = (%d, %q), want uniform 404", w.Code, w.Body.String())
			}
			if strings.Contains(instrumentPath, testWebhookCapability) {
				t.Errorf("instrumentation retained callback capability in path %q", instrumentPath)
			}
			if instrumentPath != "" && instrumentPath != redactedWebhookPath {
				t.Errorf("instrumentation path = %q, want empty or redacted", instrumentPath)
			}
			if got := fmt.Sprint(capture.Logs()); strings.Contains(got, testWebhookCapability) {
				t.Errorf("application logs retained callback capability: %s", got)
			}
		})
	}
}

func percentEncodeASCII(value string) string {
	var encoded strings.Builder
	for i := 0; i < len(value); i++ {
		_, _ = fmt.Fprintf(&encoded, "%%%02x", value[i])
	}
	return encoded.String()
}

type trackingBody struct {
	read bool
}

func (b *trackingBody) Read([]byte) (int, error) {
	b.read = true
	return 0, errors.New("body must not be read")
}

func (b *trackingBody) Close() error { return nil }

func TestWebhookCallbackCapability_RejectionPrecedesRateLimiter(t *testing.T) {
	limiter := ratelimit.New(context.Background(), &ratelimit.Config{
		Rate:            0,
		Burst:           1,
		MaxClients:      1,
		CleanupInterval: time.Hour,
	}, gcplog.NewNoOpLogger())
	h := newCallbackCapabilityHandler(t, testWebhookCapability, func(cfg *HandlerConfig) {
		cfg.RateLimiter = limiter
	})
	router := h.RegisterRoutes()

	for range 3 {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, verificationRequest("/webhook/"+strings.Repeat("1", 64)))
		if w.Code != http.StatusNotFound {
			t.Fatalf("wrong capability = %d, want 404", w.Code)
		}
	}

	w := httptest.NewRecorder()
	router.ServeHTTP(w, verificationRequest("/webhook/"+testWebhookCapability))
	if w.Code != http.StatusOK {
		t.Errorf("valid request after rejected guesses = %d, want 200 (rate-limit token must remain available)", w.Code)
	}
}

func TestWebhookCallbackCapability_RedactsBeforeInstrumentationAndLogs(t *testing.T) {
	logger, capture := gcplog.NewCaptureLogger()
	h := NewHandler(
		&portstest.MockPublisher{},
		&portstest.MockPublisher{},
		&portstest.MockSecretProvider{VerifyToken: "verify-token", SubscriptionID: testSubscriptionID},
		&portstest.MockStravaClient{},
		&portstest.MockTokenStore{}, &portstest.MockConnectionResolver{},
		portstest.NewAllowAllMockAllowlist(),
		logger,
		&HandlerConfig{
			WebhookCallbackCapability: testWebhookCapability,
		},
	)

	var instrumentPath, instrumentRequestURI string
	router := h.RegisterRoutesInstrumented(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			instrumentPath = r.URL.Path
			instrumentRequestURI = r.RequestURI
			next.ServeHTTP(w, r)
		})
	})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, verificationRequest("/webhook/"+testWebhookCapability))
	if w.Code != http.StatusOK {
		t.Fatalf("verification = %d, want 200", w.Code)
	}
	if instrumentPath != redactedWebhookPath || instrumentRequestURI != redactedWebhookPath {
		t.Errorf("instrumentation saw path=%q requestURI=%q, want %q", instrumentPath, instrumentRequestURI, redactedWebhookPath)
	}
	if got := fmt.Sprint(capture.Logs()); strings.Contains(got, testWebhookCapability) {
		t.Errorf("application logs retained callback capability: %s", got)
	}
}

func TestWebhookCallbackCapability_OTelNeverSeesCredentialPath(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() {
		if err := provider.Shutdown(context.Background()); err != nil {
			t.Errorf("shutdown trace provider: %v", err)
		}
	})

	h := newCallbackCapabilityHandler(t, testWebhookCapability, nil)
	router := h.RegisterRoutesInstrumented(func(next http.Handler) http.Handler {
		return otelhttp.NewHandler(next, "dispatcher",
			otelhttp.WithTracerProvider(provider),
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
				return r.Method + " " + r.URL.Path
			}),
		)
	})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, verificationRequest("/webhook/"+testWebhookCapability))
	if w.Code != http.StatusOK {
		t.Fatalf("verification = %d, want 200", w.Code)
	}

	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(spans))
	}
	span := spans[0]
	if strings.Contains(span.Name(), testWebhookCapability) || span.Name() != "GET "+redactedWebhookPath {
		t.Errorf("span name = %q, want redacted", span.Name())
	}
	for _, attr := range span.Attributes() {
		if strings.Contains(attr.Value.String(), testWebhookCapability) {
			t.Errorf("span attribute %q retained callback capability", attr.Key)
		}
		if attr.Key == "url.path" && attr.Value.AsString() != redactedWebhookPath {
			t.Errorf("url.path = %q, want %q", attr.Value.AsString(), redactedWebhookPath)
		}
	}
}

func TestWebhookCallbackCapability_RecordsOnlyBoundedOutcomes(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	counter, err := provider.Meter("test").Int64Counter("desirelines.io/webhook/callback_capability")
	if err != nil {
		t.Fatalf("create counter: %v", err)
	}
	h := newCallbackCapabilityHandler(t, testWebhookCapability, func(cfg *HandlerConfig) {
		cfg.CallbackCapabilityCounter = counter
	})
	router := h.RegisterRoutes()

	for _, path := range []string{
		"/webhook",
		"/webhook/" + testWebhookCapability,
		"/webhook/" + strings.Repeat("1", 64),
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, verificationRequest(path))
	}

	var rm metricdata.ResourceMetrics
	if collectErr := reader.Collect(context.Background(), &rm); collectErr != nil {
		t.Fatalf("collect metrics: %v", collectErr)
	}
	got := callbackCapabilityOutcomes(rm)
	// The retired plain route now counts as a rejection, not its own outcome.
	want := map[string]int64{
		callbackCapabilityAccepted: 1,
		callbackCapabilityRejected: 2,
	}
	if len(got) != len(want) {
		t.Fatalf("outcomes = %v, want %v", got, want)
	}
	for result, wantCount := range want {
		if got[result] != wantCount {
			t.Errorf("outcome %q = %d, want %d (all: %v)", result, got[result], wantCount, got)
		}
	}
}

func TestWebhookCallbackCapability_HTTPMetricUsesRouteTemplate(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	histogram, err := meter.Float64Histogram("test/http_duration")
	if err != nil {
		t.Fatalf("create histogram: %v", err)
	}
	counter, err := meter.Int64Counter("test/http_requests")
	if err != nil {
		t.Fatalf("create counter: %v", err)
	}
	h := newCallbackCapabilityHandler(t, testWebhookCapability, func(cfg *HandlerConfig) {
		cfg.HTTPMetrics = gcplog.RequestMetrics{Duration: histogram, Count: counter}
	})
	w := httptest.NewRecorder()
	h.RegisterRoutes().ServeHTTP(w, verificationRequest("/webhook/"+testWebhookCapability))
	if w.Code != http.StatusOK {
		t.Fatalf("verification = %d, want 200", w.Code)
	}

	var rm metricdata.ResourceMetrics
	if collectErr := reader.Collect(context.Background(), &rm); collectErr != nil {
		t.Fatalf("collect metrics: %v", collectErr)
	}
	if strings.Contains(fmt.Sprint(rm), testWebhookCapability) {
		t.Fatal("HTTP metric retained callback capability")
	}
	routes := httpRoutesByMetric(rm)
	for _, name := range []string{"test/http_duration", "test/http_requests"} {
		if got := routes[name]; len(got) != 1 || got[0] != "/webhook/{callback_capability}" {
			t.Errorf("%s http.route = %v, want one point on the route template", name, got)
		}
	}
}

// httpRoutesByMetric returns each histogram and int64 counter data point's
// http.route value, keyed by metric name.
func httpRoutesByMetric(rm metricdata.ResourceMetrics) map[string][]string {
	routes := map[string][]string{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			var sets []attribute.Set
			switch data := m.Data.(type) {
			case metricdata.Histogram[float64]:
				for _, dp := range data.DataPoints {
					sets = append(sets, dp.Attributes)
				}
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					sets = append(sets, dp.Attributes)
				}
			}
			for _, set := range sets {
				route, _ := set.Value("http.route")
				routes[m.Name] = append(routes[m.Name], route.AsString())
			}
		}
	}
	return routes
}

func callbackCapabilityOutcomes(rm metricdata.ResourceMetrics) map[string]int64 {
	out := make(map[string]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "desirelines.io/webhook/callback_capability" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, point := range sum.DataPoints {
				result, exists := point.Attributes.Value("result")
				if exists {
					out[result.AsString()] += point.Value
				}
			}
		}
	}
	return out
}

func TestWebhookCallbackCapability_MissingConfiguredSecretFailsClosed(t *testing.T) {
	for _, capability := range []string{"", "short", strings.Repeat("A", 64)} {
		t.Run(fmt.Sprintf("len_%d", len(capability)), func(t *testing.T) {
			h := newCallbackCapabilityHandler(t, capability, nil)
			w := httptest.NewRecorder()
			h.RegisterRoutes().ServeHTTP(w, verificationRequest("/webhook/"+testWebhookCapability))
			if w.Code != http.StatusNotFound {
				t.Errorf("status = %d, want 404", w.Code)
			}
		})
	}
}
