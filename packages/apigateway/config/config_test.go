package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestParseEnvironment(t *testing.T) {
	cases := []struct {
		in         string
		onCloudRun bool
		want       Environment
		wantOK     bool
	}{
		{"", false, EnvLocal, true},
		{"local", false, EnvLocal, true},
		{"dev", false, EnvDev, true},
		{"prod", false, EnvProd, true},
		{"production", false, "", false}, // typo guard: must not silently map to prod
		{"PROD", false, "", false},       // case-sensitive
		{"prouction", false, "", false},  // typo guard
		{"staging", false, "", false},    // unknown env
		// On Cloud Run the local posture is never valid, set or defaulted.
		{"", true, "", false},
		{"local", true, "", false},
		{"dev", true, EnvDev, true},
		{"prod", true, EnvProd, true},
		{"staging", true, "", false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%q/cloudrun=%v", tc.in, tc.onCloudRun), func(t *testing.T) {
			got, err := parseEnvironment(tc.in, tc.onCloudRun)
			if tc.wantOK && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("expected error for %q, got %v", tc.in, got)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLoadConfig_RefusesLocalPostureOnCloudRun(t *testing.T) {
	setMinimumLocalEnv(t)
	t.Setenv("K_SERVICE", "desirelines-api-gateway")

	for _, env := range []string{"", "local"} {
		t.Setenv("ENVIRONMENT", env)
		_, err := LoadConfig()
		if err == nil || !strings.Contains(err.Error(), "K_SERVICE is set") {
			t.Errorf("ENVIRONMENT=%q on Cloud Run: LoadConfig() error = %v, want refusal", env, err)
		}
	}
}

func TestParseEnvironment_CloudRunErrorOffersOnlyDeployedValues(t *testing.T) {
	// Following the hint must lead to a bootable value: suggesting "local" or
	// empty on Cloud Run would just trade one boot failure for another.
	_, err := parseEnvironment("production", true)
	if err == nil {
		t.Fatal("expected an error for ENVIRONMENT=production on Cloud Run")
	}
	if msg := err.Error(); strings.Contains(msg, `"local"`) || strings.Contains(msg, "empty") {
		t.Errorf("Cloud Run error suggests a local value: %v", err)
	}
}

func TestLoadConfig_RejectsEmulatorsOutsideLocal(t *testing.T) {
	for _, key := range emulatorHostVars {
		t.Run(key, func(t *testing.T) {
			setDeployedEnv(t, "prod")
			t.Setenv(key, "localhost:9099")
			if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("LoadConfig() with %s in prod: error = %v, want refusal", key, err)
			}

			setMinimumLocalEnv(t)
			t.Setenv(key, "localhost:9099")
			if _, err := LoadConfig(); err != nil {
				t.Errorf("LoadConfig() with %s in local: unexpected error %v", key, err)
			}
		})
	}
}

func TestEnvironment_Predicates(t *testing.T) {
	if !EnvLocal.IsLocal() {
		t.Error("EnvLocal.IsLocal() should be true")
	}
	if EnvDev.IsLocal() {
		t.Error("EnvDev.IsLocal() should be false")
	}
	if EnvProd.IsLocal() {
		t.Error("EnvProd.IsLocal() should be false")
	}

	if EnvLocal.IsProduction() {
		t.Error("EnvLocal.IsProduction() should be false")
	}
	if EnvDev.IsProduction() {
		t.Error("EnvDev.IsProduction() should be false")
	}
	if !EnvProd.IsProduction() {
		t.Error("EnvProd.IsProduction() should be true")
	}
}

func TestLoadConfig_RequiresReadinessOIDCInDeployedEnvironments(t *testing.T) {
	setDeployedEnv(t, "dev")
	t.Setenv("READINESS_AUDIENCE", "")
	t.Setenv("READINESS_CALLER_SUBJECT", "")

	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "READINESS_AUDIENCE") {
		t.Fatalf("LoadConfig() error = %v, want missing READINESS_AUDIENCE", err)
	}

	t.Setenv("READINESS_AUDIENCE", "https://desirelines-dev.web.app/api/ready")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "READINESS_CALLER_SUBJECT") {
		t.Fatalf("LoadConfig() error = %v, want missing READINESS_CALLER_SUBJECT", err)
	}

	t.Setenv("READINESS_CALLER_SUBJECT", "123456789012345678901")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() unexpected error: %v", err)
	}
	if cfg.ReadinessAudience != "https://desirelines-dev.web.app/api/ready" ||
		cfg.ReadinessCallerSubject != "123456789012345678901" {
		t.Errorf("readiness OIDC config not loaded: %+v", cfg)
	}
}

func TestLoadConfig_RejectsInvalidReadinessOIDCConfig(t *testing.T) {
	setDeployedEnv(t, "prod")
	t.Setenv("READINESS_AUDIENCE", "http://insecure.example/ready")
	t.Setenv("READINESS_CALLER_SUBJECT", "not-numeric")

	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "absolute HTTPS URL") {
		t.Fatalf("LoadConfig() error = %v, want HTTPS audience rejection", err)
	}

	t.Setenv("READINESS_AUDIENCE", "https://app.example.com/api/ready")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "decimal digits") {
		t.Fatalf("LoadConfig() error = %v, want numeric subject rejection", err)
	}
}

func TestLoadConfig_AllowlistCacheTTL(t *testing.T) {
	setMinimumLocalEnv(t)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig default: %v", err)
	}
	if cfg.AllowlistCacheTTL != DefaultAllowlistCacheTTL {
		t.Errorf("default cache TTL = %v, want %v", cfg.AllowlistCacheTTL, DefaultAllowlistCacheTTL)
	}

	t.Setenv("API_ALLOWLIST_CACHE_TTL", "0")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig disabled cache: %v", err)
	}
	if cfg.AllowlistCacheTTL != 0 {
		t.Errorf("disabled cache TTL = %v, want 0", cfg.AllowlistCacheTTL)
	}

	t.Setenv("API_ALLOWLIST_CACHE_TTL", "-1s")
	if _, err = LoadConfig(); err == nil || !strings.Contains(err.Error(), "must not be negative") {
		t.Fatalf("LoadConfig negative TTL error = %v", err)
	}
}

func TestLoadConfig_ReadinessCanaryUserID(t *testing.T) {
	setMinimumLocalEnv(t)

	t.Setenv("READINESS_CANARY_USER_ID", "")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig empty canary: %v", err)
	}
	if cfg.ReadinessCanaryUserID != "" {
		t.Errorf("empty canary = %q, want empty", cfg.ReadinessCanaryUserID)
	}

	t.Setenv("READINESS_CANARY_USER_ID", "uid-canary-valid-01")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig valid canary: %v", err)
	}
	if cfg.ReadinessCanaryUserID != "uid-canary-valid-01" {
		t.Errorf("valid canary = %q, want %q", cfg.ReadinessCanaryUserID, "uid-canary-valid-01")
	}

	for _, bad := range []string{
		"   ",
		" leading",
		"trailing ",
		"embedded space",
		"bad\nuid",
		"bad\x7fuid",
		"non-ascii-\u00e9",
		strings.Repeat("a", maxReadinessCanaryUserIDRunes+1),
	} {
		t.Setenv("READINESS_CANARY_USER_ID", bad)
		if _, err = LoadConfig(); err == nil {
			t.Errorf("LoadConfig(%q) = nil, want error", bad)
		}
	}
}

func setMinimumLocalEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GCP_PROJECT_ID", "test-project")
	t.Setenv("FRONTEND_URL", "http://localhost:5173")
	t.Setenv("AUTH_CALLBACK_URL", "http://localhost:8084/api/auth/callback")
	t.Setenv("ENVIRONMENT", "local")
	t.Setenv("K_SERVICE", "") // as off Cloud Run, even if the test host sets it
}

// setDeployedEnv sets a complete, valid dev or prod configuration with no
// emulators, so a test can change one variable and see only that effect.
func setDeployedEnv(t *testing.T, env string) {
	t.Helper()
	t.Setenv("GCP_PROJECT_ID", "test-project")
	t.Setenv("FIRESTORE_DATABASE", "test-db")
	t.Setenv("FRONTEND_URL", "https://app.example.com")
	t.Setenv("AUTH_CALLBACK_URL", "https://app.example.com/api/auth/callback")
	t.Setenv("ENVIRONMENT", env)
	t.Setenv("READINESS_AUDIENCE", "https://app.example.com/api/ready")
	t.Setenv("READINESS_CALLER_SUBJECT", "123456789012345678901")
	t.Setenv("K_SERVICE", "")
	for _, key := range emulatorHostVars {
		t.Setenv(key, "")
	}
}

func TestConfig_LogAttrs_OmitsSecrets(t *testing.T) {
	// Construct a Config with values that look like secrets to verify
	// none of them leak through LogAttrs. Real secrets are loaded via
	// secrets.LoadFromMount and never stored on Config, but we still
	// guard against a future regression where someone adds a secret
	// field and forgets to exclude it from LogAttrs.
	cfg := &Config{
		Environment:            EnvDev,
		GCPProjectID:           "test-project",
		FirestoreDatabase:      "test-db",
		FrontendURL:            "https://desirelines.example",
		AuthCallbackURL:        "https://desirelines.example/api/auth/callback",
		AllowedOrigins:         []string{"https://desirelines.example"},
		ReadTimeout:            30 * time.Second,
		WriteTimeout:           30 * time.Second,
		ReadHeaderTimeout:      10 * time.Second,
		ShutdownTimeout:        8 * time.Second,
		ReadinessTimeout:       10 * time.Second,
		ReadinessCallerSubject: "999888777666",
		ReadinessCanaryUserID:  "SECRET_CANARY_UID_DO_NOT_LOG",
	}

	attrs := cfg.LogAttrs()
	rendered := fmt.Sprint(attrs...)

	// Sanity: expected operational fields are present
	if !strings.Contains(rendered, "https://desirelines.example") {
		t.Errorf("LogAttrs missing expected frontend URL: %s", rendered)
	}
	if !strings.Contains(rendered, "test-project") {
		t.Errorf("LogAttrs missing expected gcp_project_id: %s", rendered)
	}
	if !strings.Contains(rendered, "dev") {
		t.Errorf("LogAttrs missing expected environment: %s", rendered)
	}

	// Allowed origins must be redacted to a count, not the values
	// themselves (defensive — origins aren't secret today, but the
	// pattern matters).
	if !strings.Contains(rendered, "allowed_origins_count") {
		t.Errorf("LogAttrs missing allowed_origins_count: %s", rendered)
	}

	// Pattern check: anything looking like a secret canary token must
	// not appear. (The current Config struct holds no secret fields —
	// secrets are loaded out-of-band via secrets.LoadFromMount — but
	// this test fails loudly if a future change adds one and forgets
	// to redact it.)
	canaries := []string{
		"SECRET_PASSWORD",
		"private-key",
		"AKIA",
		"999888777666",
		"SECRET_CANARY_UID_DO_NOT_LOG",
	}
	for _, canary := range canaries {
		if strings.Contains(rendered, canary) {
			t.Errorf("LogAttrs leaked canary %q: %s", canary, rendered)
		}
	}
	foundCanaryFlag := false
	for i := 0; i+1 < len(attrs); i += 2 {
		if attrs[i] == "readiness_canary_configured" {
			foundCanaryFlag = true
			if attrs[i+1] != true {
				t.Errorf("LogAttrs readiness_canary_configured = %v, want true", attrs[i+1])
			}
		}
	}
	if !foundCanaryFlag {
		t.Errorf("LogAttrs missing readiness_canary_configured attribute: %v", attrs)
	}
}

// The two shutdown phases run one after the other, so the invariant that
// matters is that their sum never exceeds the configured total — that sum is
// what has to fit inside Cloud Run's termination grace period.
func TestConfig_ShutdownBudgets(t *testing.T) {
	t.Run("splits the default budget with the drain taking the larger share", func(t *testing.T) {
		c := &Config{ShutdownTimeout: DefaultShutdownTimeout}
		drain, flush := c.ShutdownBudgets()

		if drain+flush != DefaultShutdownTimeout {
			t.Errorf("drain+flush = %v, want exactly %v", drain+flush, DefaultShutdownTimeout)
		}
		if drain <= flush {
			t.Errorf("drain = %v, flush = %v; drain should get the larger share", drain, flush)
		}
		if flush <= 0 {
			t.Errorf("flush = %v; the telemetry flush must get a non-zero budget", flush)
		}
	})

	t.Run("default total fits inside Cloud Run's 10s termination grace", func(t *testing.T) {
		// The regression this guards: both phases previously used the full
		// 30s ShutdownTimeout, so shutdown could run 60s against a 10s grace
		// and the flush was always SIGKILLed.
		const cloudRunGracePeriod = 10 * time.Second
		if DefaultShutdownTimeout >= cloudRunGracePeriod {
			t.Errorf("DefaultShutdownTimeout = %v, must be under the %v grace period",
				DefaultShutdownTimeout, cloudRunGracePeriod)
		}
	})

	t.Run("sum is preserved for arbitrary totals", func(t *testing.T) {
		for _, total := range []time.Duration{
			0, time.Second, 3 * time.Second, 8 * time.Second, 30 * time.Second,
		} {
			c := &Config{ShutdownTimeout: total}
			drain, flush := c.ShutdownBudgets()
			if drain+flush != total {
				t.Errorf("total %v: drain+flush = %v, want %v", total, drain+flush, total)
			}
			if drain < 0 || flush < 0 {
				t.Errorf("total %v: negative budget drain=%v flush=%v", total, drain, flush)
			}
		}
	})
}

func TestLoadSignInEmail(t *testing.T) {
	for _, key := range []string{"SIGN_IN_EMAIL_FROM", "SMTP_ADDRESS", "SMTP_USERNAME"} {
		t.Setenv(key, "")
	}
	if got, err := loadSignInEmail(); err != nil || got.From != "" {
		t.Errorf("unset = %+v, %v", got, err)
	}
	t.Setenv("SIGN_IN_EMAIL_FROM", "signin@example.com")
	if _, err := loadSignInEmail(); err == nil {
		t.Error("a sender without a provider must stop the gateway from starting")
	}
	t.Setenv("SMTP_ADDRESS", "smtp.example.com:465")
	t.Setenv("SMTP_USERNAME", "user")
	want := SignInEmail{From: "signin@example.com", SMTPAddress: "smtp.example.com:465", SMTPUsername: "user"}
	if got, err := loadSignInEmail(); err != nil || got != want {
		t.Errorf("set = %+v, %v", got, err)
	}
}
