package middleware

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/api/option"
)

const testFirebaseProjectID = "desirelines-jwt-test"

type localFirebaseCertFixture struct {
	client     *auth.Client
	goodKey    *rsa.PrivateKey
	rogueKey   *rsa.PrivateKey
	goodKID    string
	goodCertPM []byte
}

func newLocalFirebaseCertFixture(t *testing.T) *localFirebaseCertFixture {
	t.Helper()
	goodKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate good RSA key: %v", err)
	}
	rogueKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rogue RSA key: %v", err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "securetoken.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &goodKey.PublicKey, goodKey)
	if err != nil {
		t.Fatalf("create test cert: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	const kid = "test-kid-1"
	certMapJSON, err := json.Marshal(map[string]string{kid: string(certPEM)})
	if err != nil {
		t.Fatalf("marshal cert map: %v", err)
	}

	// Serve the local RSA-2048 X.509 cert map from an in-process TLS server and
	// clone http.DefaultTransport (*http.Transport) to route cert fetches there.
	// google.golang.org/api/transport clones *http.Transport (not arbitrary
	// RoundTrippers), so this runs the real Firebase Admin SDK RS256 verifier
	// with zero external network access.
	certServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "securetoken@system.gserviceaccount.com") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		if _, werr := w.Write(certMapJSON); werr != nil {
			t.Errorf("write test cert map: %v", werr)
		}
	}))
	t.Cleanup(certServer.Close)

	origTransport := http.DefaultTransport
	baseTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatal("http.DefaultTransport is not *http.Transport")
	}
	localTransport := baseTransport.Clone()
	certTransport, ok := certServer.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatal("certServer transport is not *http.Transport")
	}
	serverTLS := certTransport.TLSClientConfig.Clone()
	serverTLS.ServerName = "127.0.0.1"
	localTransport.TLSClientConfig = serverTLS
	localTransport.DialTLSContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		dialer := &tls.Dialer{Config: serverTLS}
		return dialer.DialContext(ctx, network, certServer.Listener.Addr().String())
	}
	http.DefaultTransport = localTransport
	t.Cleanup(func() {
		http.DefaultTransport = origTransport
		localTransport.CloseIdleConnections()
	})

	// Clear emulator env vars during this test so Firebase Admin SDK executes
	// real RS256 signature and claim validation rather than emulator bypass mode.
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "")

	app, err := firebase.NewApp(context.Background(),
		&firebase.Config{ProjectID: testFirebaseProjectID},
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatalf("firebase.NewApp: %v", err)
	}
	client, err := app.Auth(context.Background())
	if err != nil {
		t.Fatalf("app.Auth: %v", err)
	}
	return &localFirebaseCertFixture{
		client:     client,
		goodKey:    goodKey,
		rogueKey:   rogueKey,
		goodKID:    kid,
		goodCertPM: certPEM,
	}
}

func (f *localFirebaseCertFixture) signIDToken(t *testing.T, kid string, key *rsa.PrivateKey, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	if kid != "" {
		tok.Header["kid"] = kid
	}
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign RS256 token: %v", err)
	}
	return signed
}

func baseIDTokenClaims(uid string, now time.Time) jwt.MapClaims {
	return jwt.MapClaims{
		"iss":       "https://securetoken.google.com/" + testFirebaseProjectID,
		"aud":       testFirebaseProjectID,
		"sub":       uid,
		"user_id":   uid,
		"auth_time": now.Add(-time.Minute).Unix(),
		"iat":       now.Add(-time.Minute).Unix(),
		"exp":       now.Add(time.Hour).Unix(),
		"email":     "secret-claim@example.test",
	}
}

func forgeAlgNoneJWT(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT","kid":"test-kid-1"}`))
	body, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal alg=none claims: %v", err)
	}
	return hdr + "." + base64.RawURLEncoding.EncodeToString(body) + "."
}

func forgeHS256ConfusionJWT(t *testing.T, certPEM []byte, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tok.Header["kid"] = "test-kid-1"
	signed, err := tok.SignedString(certPEM)
	if err != nil {
		t.Fatalf("sign HS256 confusion token: %v", err)
	}
	return signed
}

// TestAuthMiddleware_RealFirebaseJWTValidation exercises the real Firebase
// Admin SDK VerifyIDToken implementation against forged, tampered, expired,
// wrong-project, custom, and malformed JWTs and proves no raw token or decoded
// claim leaks into HTTP responses or structured logs.
func TestAuthMiddleware_RealFirebaseJWTValidation(t *testing.T) {
	fx := newLocalFirebaseCertFixture(t)
	now := time.Now()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	am := newAllowAllMiddleware(t, fx.client, logger, nil)

	var gotUID string
	handler := am.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUID = GetUserID(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	// 1. Positive checks for both legacy numeric UID and independent nonnumeric UID.
	for _, uid := range []string{"900000101", "uid-indep-nonnumeric-b9f2"} {
		t.Run("valid_"+uid, func(t *testing.T) {
			gotUID = ""
			tok := fx.signIDToken(t, fx.goodKID, fx.goodKey, baseIDTokenClaims(uid, now))
			req := httptest.NewRequest(http.MethodGet, "/v1/activities", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusOK || gotUID != uid {
				t.Fatalf("status=%d uid=%q, want 200 and %q (logs=%s)", w.Code, gotUID, uid, logBuf.String())
			}
		})
	}

	// Pin Firebase Admin SDK's documented 300s clock-skew grace window: a token
	// expired 10s ago is accepted, while one expired 305s ago (tested below) is rejected.
	t.Run("valid_expired_within_300s_clock_skew", func(t *testing.T) {
		gotUID = ""
		withinSkew := baseIDTokenClaims("900000101", now)
		withinSkew["exp"] = now.Add(-10 * time.Second).Unix()
		tok := fx.signIDToken(t, fx.goodKID, fx.goodKey, withinSkew)
		req := httptest.NewRequest(http.MethodGet, "/v1/activities", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK || gotUID != "900000101" {
			t.Fatalf("within-skew token: status=%d uid=%q, want 200 and 900000101", w.Code, gotUID)
		}
	})

	// 2. Cryptographic, claim, and boundary-time rejections.
	wrongAud := baseIDTokenClaims("900000101", now)
	wrongAud["aud"] = "other-firebase-project"

	wrongIss := baseIDTokenClaims("900000101", now)
	wrongIss["iss"] = "https://securetoken.google.com/other-firebase-project"

	emptySub := baseIDTokenClaims("", now)
	oversizedSub := baseIDTokenClaims(strings.Repeat("x", 129), now)

	expired := baseIDTokenClaims("900000101", now)
	expired["exp"] = now.Add(-305 * time.Second).Unix() // beyond Firebase SDK's 300s clockSkewSeconds

	futureIAT := baseIDTokenClaims("900000101", now)
	futureIAT["iat"] = now.Add(305 * time.Second).Unix() // beyond Firebase SDK's 300s clockSkewSeconds

	invalidAuthTime := baseIDTokenClaims("900000101", now)
	invalidAuthTime["auth_time"] = "not-an-epoch"

	customTokenClaims := jwt.MapClaims{
		"iss": "api-gateway@test.iam.gserviceaccount.com",
		"sub": "api-gateway@test.iam.gserviceaccount.com",
		"aud": "https://identitytoolkit.googleapis.com/google.identity.identitytoolkit.v1.IdentityToolkit",
		"uid": "900000101",
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
	}

	rejectCases := []struct {
		name  string
		token string
	}{
		{"alg_none", forgeAlgNoneJWT(t, baseIDTokenClaims("900000101", now))},
		{"hs256_alg_confusion", forgeHS256ConfusionJWT(t, fx.goodCertPM, baseIDTokenClaims("900000101", now))},
		{"unknown_kid", fx.signIDToken(t, "stale-unknown-kid", fx.goodKey, baseIDTokenClaims("900000101", now))},
		{"missing_kid", fx.signIDToken(t, "", fx.goodKey, baseIDTokenClaims("900000101", now))},
		{"bad_signature_rogue_key", fx.signIDToken(t, fx.goodKID, fx.rogueKey, baseIDTokenClaims("900000101", now))},
		{"wrong_aud", fx.signIDToken(t, fx.goodKID, fx.goodKey, wrongAud)},
		{"wrong_iss", fx.signIDToken(t, fx.goodKID, fx.goodKey, wrongIss)},
		{"empty_sub", fx.signIDToken(t, fx.goodKID, fx.goodKey, emptySub)},
		{"oversized_sub", fx.signIDToken(t, fx.goodKID, fx.goodKey, oversizedSub)},
		{"expired_past_clock_skew", fx.signIDToken(t, fx.goodKID, fx.goodKey, expired)},
		{"future_iat_past_clock_skew", fx.signIDToken(t, fx.goodKID, fx.goodKey, futureIAT)},
		{"invalid_auth_time_claim_type", fx.signIDToken(t, fx.goodKID, fx.goodKey, invalidAuthTime)},
		{"firebase_custom_token", fx.signIDToken(t, fx.goodKID, fx.goodKey, customTokenClaims)},
		{"malformed_segments", "not-even-three-parts"},
		{"malformed_base64", "!!!notbase64!!!.@@@notbase64@@@.###notbase64###"},
	}

	for _, tc := range rejectCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			logBuf.Reset()
			req := httptest.NewRequest(http.MethodGet, "/v1/activities", nil)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			assertUniformUnauthorized(t, tc.name, w, tc.token, logBuf.String())
		})
	}
}

// TestAuthMiddleware_HeaderSmugglingAndUniformErrors pins RFC 6750 bearer
// header parsing: duplicate Authorization headers, multiple schemes, and
// leading/trailing/embedded whitespace must be rejected before Firebase is
// called, while scheme matching remains case-insensitive per RFC 9110.
func TestAuthMiddleware_HeaderSmugglingAndUniformErrors(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	t.Run("case_insensitive_bearer_scheme_accepted", func(t *testing.T) {
		for _, scheme := range []string{"bearer", "BEARER", "BeArEr"} {
			verifier := &MockTokenVerifier{Token: &auth.Token{UID: "900000101"}}
			am := newAllowAllMiddleware(t, verifier, logger, nil)
			req := httptest.NewRequest(http.MethodGet, "/v1/activities", nil)
			req.Header.Set("Authorization", scheme+" valid-token")
			w := httptest.NewRecorder()
			am.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})).ServeHTTP(w, req)
			if w.Code != http.StatusOK || !verifier.Called {
				t.Errorf("scheme %q: status=%d called=%v, want 200 and verifier called", scheme, w.Code, verifier.Called)
			}
		}
	})

	rejectLocally := []struct {
		name    string
		headers []string
	}{
		{"empty_header_value", []string{""}},
		{"duplicate_valid_first", []string{"Bearer secret-valid-tok", "Bearer secret-other-tok"}},
		{"duplicate_empty_first", []string{"", "Bearer secret-valid-tok"}},
		{"duplicate_bogus_first", []string{"Bearer secret-other-tok", "Bearer secret-valid-tok"}},
		{"double_space_prefix", []string{"Bearer  secret-valid-tok"}},
		{"trailing_space", []string{"Bearer secret-valid-tok "}},
		{"embedded_space_extra_token", []string{"Bearer secret-valid-tok extra"}},
		{"tab_separator", []string{"Bearer\tsecret-valid-tok"}},
		{"basic_scheme", []string{"Basic dXNlcjpwYXNz"}},
		{"multiple_schemes", []string{"Bearer Basic secret-valid-tok"}},
	}

	for _, tc := range rejectLocally {
		t.Run(tc.name, func(t *testing.T) {
			logBuf.Reset()
			verifier := &MockTokenVerifier{Token: &auth.Token{UID: "900000101"}}
			am := newAllowAllMiddleware(t, verifier, logger, nil)
			req := httptest.NewRequest(http.MethodGet, "/v1/activities", nil)
			for _, h := range tc.headers {
				req.Header.Add("Authorization", h)
			}
			w := httptest.NewRecorder()
			am.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})).ServeHTTP(w, req)

			if verifier.Called {
				t.Errorf("%s: VerifyIDToken was called, want local rejection before Firebase", tc.name)
			}
			assertUniformUnauthorized(t, tc.name, w, "secret-valid-tok", logBuf.String())
		})
	}
}

func assertUniformUnauthorized(t *testing.T, label string, w *httptest.ResponseRecorder, secretToken, logs string) {
	t.Helper()
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("%s: status=%d, want 401 (body=%s)", label, w.Code, w.Body.String())
	}
	if got := w.Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Errorf("%s: WWW-Authenticate = %q, want Bearer", label, got)
	}
	var payload map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("%s: invalid JSON error body %q: %v", label, w.Body.String(), err)
	}
	if payload["error"] != "Authentication failed" || payload["code"] != "UNAUTHORIZED" {
		t.Errorf("%s: non-uniform error payload %+v", label, payload)
	}
	// Neither HTTP responses nor structured logs may leak raw bearer tokens or decoded claims.
	for _, sensitive := range []string{secretToken, "secret-claim@example.test"} {
		if sensitive == "" {
			continue
		}
		if strings.Contains(w.Body.String(), sensitive) {
			t.Errorf("%s: HTTP response leaked sensitive token/claim %q", label, sensitive)
		}
		if strings.Contains(logs, sensitive) {
			t.Errorf("%s: structured logs leaked sensitive token/claim %q", label, sensitive)
		}
	}
}
