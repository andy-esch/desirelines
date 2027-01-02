package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultReadTimeout is the default read timeout for HTTP requests.
	DefaultReadTimeout = 30 * time.Second
	// DefaultWriteTimeout is the default write timeout for HTTP requests.
	DefaultWriteTimeout = 30 * time.Second
	// DefaultReadHeaderTimeout is the default read header timeout for HTTP requests.
	DefaultReadHeaderTimeout = 10 * time.Second
	// DefaultShutdownTimeout is the total budget for graceful shutdown. The
	// HTTP drain and the telemetry flush run one after the other and share it —
	// see Config.ShutdownBudgets.
	//
	// It has to fit inside Cloud Run's termination grace period (10s; the
	// deployment does not override it). A budget larger than the grace period
	// is not really a budget: the container is SIGKILLed at 10s either way, so
	// an oversized value only changes *where* the work gets cut off. It used to
	// be cut off mid telemetry-flush, which lost the spans and metrics for the
	// shutdown itself — exactly the window you want instrumented. 8s leaves
	// ~2s of margin for the rest of process teardown.
	DefaultShutdownTimeout = 8 * time.Second

	// shutdownDrainNumerator and shutdownDrainDenominator split the total
	// shutdown budget between the HTTP drain and the telemetry flush.
	// In-flight requests are user-visible and telemetry is not, so the drain
	// takes the larger share, while the flush keeps enough to push one final
	// batch instead of being cut off entirely.
	shutdownDrainNumerator   = 5
	shutdownDrainDenominator = 8
	// DefaultReadinessTimeout is the default timeout for the /api/ready DB
	// probe. Must accommodate Neon cold-start latency since the hourly Cloud
	// Scheduler probe almost always wakes a suspended compute.
	DefaultReadinessTimeout = 10 * time.Second
	// DefaultAllowlistCacheTTL bounds the window in which an already-authorized
	// API session can remain usable after out-of-process allowlist removal. The
	// short positive-only cache avoids one Firestore read per map tile while
	// keeping revocation bounded. Set API_ALLOWLIST_CACHE_TTL to 0 to disable.
	DefaultAllowlistCacheTTL = 30 * time.Second
	// maxReadinessCanaryUserIDRunes mirrors Firebase Auth's 128-character UID
	// limit and postgres.maxTenantIDRunes so a misconfigured canary UID fails
	// boot immediately rather than failing every /api/ready probe.
	maxReadinessCanaryUserIDRunes = 128
)

// Environment is the deployment environment. Use the IsLocal /
// IsProduction predicates instead of comparing strings — those keep
// callers spelling-typo-free.
type Environment string

const (
	// EnvLocal is the local development environment (also returned for an
	// empty ENVIRONMENT, except on Cloud Run).
	EnvLocal Environment = "local"
	// EnvDev is the Cloud Run dev environment.
	EnvDev Environment = "dev"
	// EnvProd is the Cloud Run production environment.
	EnvProd Environment = "prod"
)

// IsLocal reports whether the environment is local development.
// Use this rather than == "" or == "local" so callers don't have
// to know about the empty-string-as-local lenient parsing rule.
func (e Environment) IsLocal() bool { return e == EnvLocal }

// IsProduction reports whether the environment is the production
// Cloud Run service. False for local and dev.
func (e Environment) IsProduction() bool { return e == EnvProd }

// parseEnvironment validates the ENVIRONMENT env var. Any unknown value
// returns an error so typos like "prouction" fail boot rather than silently
// behaving as if production.
//
// Off Cloud Run, an empty value is accepted as EnvLocal so local devs needn't
// set the var. On Cloud Run (onCloudRun) only dev and prod are accepted: the
// local posture relaxes CORS, cookies, auth and the database TLS check, so a
// deployed service that lost its ENVIRONMENT value must fail boot instead.
func parseEnvironment(s string, onCloudRun bool) (Environment, error) {
	switch {
	case s == string(EnvDev):
		return EnvDev, nil
	case s == string(EnvProd):
		return EnvProd, nil
	case onCloudRun:
		return "", fmt.Errorf(
			"invalid ENVIRONMENT %q on Cloud Run (K_SERVICE is set): expected %q or %q",
			s, EnvDev, EnvProd)
	case s == "" || s == string(EnvLocal):
		return EnvLocal, nil
	default:
		return "", fmt.Errorf(
			"invalid ENVIRONMENT %q (expected one of: %q, %q, %q, or empty)",
			s, EnvLocal, EnvDev, EnvProd)
	}
}

// loadEnvironment reads ENVIRONMENT and refuses the combinations that would
// start a deployed service with local behavior or against an emulator.
func loadEnvironment() (Environment, error) {
	// Cloud Run sets K_SERVICE on every service revision; local runs never do.
	env, err := parseEnvironment(os.Getenv("ENVIRONMENT"), os.Getenv("K_SERVICE") != "")
	if err != nil {
		return "", err
	}
	if emuErr := rejectEmulatorsOutsideLocal(env); emuErr != nil {
		return "", emuErr
	}
	return env, nil
}

// emulatorHostVars are the emulator switches honored by the SDKs the gateway
// uses. Each one silently redirects its SDK, and the Firebase Auth emulator
// mode also skips ID token signature checks.
var emulatorHostVars = []string{"FIREBASE_AUTH_EMULATOR_HOST", "FIRESTORE_EMULATOR_HOST", "PUBSUB_EMULATOR_HOST"}

// rejectEmulatorsOutsideLocal fails boot when a dev or prod service would
// start against an emulator, for example from an env block copied from local.
func rejectEmulatorsOutsideLocal(env Environment) error {
	if env.IsLocal() {
		return nil
	}
	for _, key := range emulatorHostVars {
		if os.Getenv(key) != "" {
			return fmt.Errorf("%s is set with ENVIRONMENT=%q; emulators are for local development only", key, env)
		}
	}
	return nil
}

// Config holds non-secret configuration for the API Gateway.
// Secrets (Strava credentials, database connection, state secret) are loaded
// separately via secrets.LoadFromMount for Infisical mount support.
type Config struct {
	// GCPProjectID is the GCP project ID (from GCP_PROJECT_ID or GOOGLE_CLOUD_PROJECT).
	GCPProjectID string
	// FirestoreDatabase is the named Firestore database (e.g., "desirelines-user-configs").
	FirestoreDatabase string
	// FrontendURL is the URL of the frontend application (for OAuth redirects).
	FrontendURL string
	// AuthCallbackURL is the OAuth callback URL for Strava auth flow.
	AuthCallbackURL string
	// AllowedOrigins is the list of allowed CORS origins.
	AllowedOrigins []string
	// Environment is the deployment environment. Use the IsLocal /
	// IsProduction predicates rather than direct equality.
	Environment Environment
	// ReadTimeout is the HTTP server read timeout.
	ReadTimeout time.Duration
	// WriteTimeout is the HTTP server write timeout.
	WriteTimeout time.Duration
	// ReadHeaderTimeout is the HTTP server read header timeout.
	ReadHeaderTimeout time.Duration
	// ShutdownTimeout is the total budget for graceful shutdown, shared by the
	// HTTP drain and the telemetry flush. Read it through ShutdownBudgets
	// rather than using it directly for either phase.
	ShutdownTimeout time.Duration
	// ReadinessTimeout is the timeout applied to the /api/ready DB probe.
	ReadinessTimeout time.Duration
	// ReadinessAudience is the exact audience on the Cloud Scheduler OIDC token
	// used to access the otherwise-private deep readiness probe.
	ReadinessAudience string
	// ReadinessCallerSubject is the scheduler service account's immutable numeric
	// unique ID (the OIDC sub claim). It is intentionally not logged.
	ReadinessCallerSubject string
	// ReadinessCanaryUserID is an optional designated account UID known to have
	// activities, routes/regions, and external-ID mappings. When set, /api/ready
	// runs a read-only tenant canary under active RLS to catch silent zero-row
	// responses. Intentionally not logged.
	ReadinessCanaryUserID string
	// AllowlistCacheTTL controls the positive per-request authorization cache.
	// Zero disables it; negative decisions and Firestore errors are never cached.
	AllowlistCacheTTL time.Duration
	// AccountDeletionTopic is the Pub/Sub topic the deletion service consumes. Empty
	// turns off the account deletion endpoint.
	AccountDeletionTopic string
	// SignInEmail sends sign-in links. An empty From turns off the endpoint.
	SignInEmail SignInEmail
}

// SignInEmail is the mail provider's account, without its password.
type SignInEmail struct {
	From, SMTPAddress, SMTPUsername string
}

func loadSignInEmail() (SignInEmail, error) {
	from := os.Getenv("SIGN_IN_EMAIL_FROM")
	if from == "" {
		return SignInEmail{}, nil
	}
	address, err := getRequiredEnv("SMTP_ADDRESS")
	if err != nil {
		return SignInEmail{}, err
	}
	username, err := getRequiredEnv("SMTP_USERNAME")
	if err != nil {
		return SignInEmail{}, err
	}
	return SignInEmail{From: from, SMTPAddress: address, SMTPUsername: username}, nil
}

// LoadConfig loads non-secret configuration from environment variables.
// Secrets are loaded separately via secrets.LoadFromMount for Infisical mount support.
// Returns an error if required configuration is missing.
func LoadConfig() (*Config, error) {
	// Validate required environment variables first (fail fast).
	// GCP_PROJECT_ID has a fallback (GOOGLE_CLOUD_PROJECT) so it's handled separately.
	gcpProjectID := os.Getenv("GCP_PROJECT_ID")
	if gcpProjectID == "" {
		gcpProjectID = os.Getenv("GOOGLE_CLOUD_PROJECT")
	}
	if gcpProjectID == "" {
		return nil, fmt.Errorf("required environment variable GCP_PROJECT_ID or GOOGLE_CLOUD_PROJECT is not set")
	}

	environment, err := loadEnvironment()
	if err != nil {
		return nil, err
	}

	// FIRESTORE_DATABASE is required in dev and prod but optional in local dev,
	// where a mock auth store replaces Firestore.
	firestoreDatabase := os.Getenv("FIRESTORE_DATABASE")
	if firestoreDatabase == "" && !environment.IsLocal() {
		return nil, fmt.Errorf("required environment variable FIRESTORE_DATABASE is not set")
	}

	frontendURL, err := getRequiredEnv("FRONTEND_URL")
	if err != nil {
		return nil, err
	}

	authCallbackURL, err := getRequiredEnv("AUTH_CALLBACK_URL")
	if err != nil {
		return nil, err
	}

	timeouts, err := loadServerTimeouts()
	if err != nil {
		return nil, err
	}

	allowlistCacheTTL, err := parseDurationEnvAllowZero("API_ALLOWLIST_CACHE_TTL", DefaultAllowlistCacheTTL)
	if err != nil {
		return nil, err
	}

	readinessAudience, readinessCallerSubject, err := loadReadinessOIDCConfig(environment)
	if err != nil {
		return nil, err
	}

	readinessCanaryUserID, err := loadOptionalCanaryUserID("READINESS_CANARY_USER_ID")
	if err != nil {
		return nil, err
	}

	signInEmail, err := loadSignInEmail()
	if err != nil {
		return nil, err
	}

	return &Config{
		GCPProjectID:           gcpProjectID,
		FirestoreDatabase:      firestoreDatabase,
		FrontendURL:            frontendURL,
		AuthCallbackURL:        authCallbackURL,
		AllowedOrigins:         parseCommaSeparated(os.Getenv("ALLOWED_ORIGINS")),
		Environment:            environment,
		ReadTimeout:            timeouts.read,
		WriteTimeout:           timeouts.write,
		ReadHeaderTimeout:      timeouts.readHeader,
		ShutdownTimeout:        timeouts.shutdown,
		ReadinessTimeout:       timeouts.readiness,
		ReadinessAudience:      readinessAudience,
		ReadinessCallerSubject: readinessCallerSubject,
		ReadinessCanaryUserID:  readinessCanaryUserID,
		AllowlistCacheTTL:      allowlistCacheTTL,
		AccountDeletionTopic:   os.Getenv("ACCOUNT_DELETION_TOPIC"),
		SignInEmail:            signInEmail,
	}, nil
}

type serverTimeouts struct {
	read       time.Duration
	write      time.Duration
	readHeader time.Duration
	shutdown   time.Duration
	readiness  time.Duration
}

func loadServerTimeouts() (serverTimeouts, error) {
	readTimeout, err := parseDurationEnvSeconds("SERVER_READ_TIMEOUT", DefaultReadTimeout)
	if err != nil {
		return serverTimeouts{}, err
	}
	writeTimeout, err := parseDurationEnvSeconds("SERVER_WRITE_TIMEOUT", DefaultWriteTimeout)
	if err != nil {
		return serverTimeouts{}, err
	}
	readHeaderTimeout, err := parseDurationEnvSeconds("SERVER_READ_HEADER_TIMEOUT", DefaultReadHeaderTimeout)
	if err != nil {
		return serverTimeouts{}, err
	}
	shutdownTimeout, err := parseDurationEnvSeconds("SERVER_SHUTDOWN_TIMEOUT", DefaultShutdownTimeout)
	if err != nil {
		return serverTimeouts{}, err
	}
	readinessTimeout, err := parseDurationEnvSeconds("READINESS_TIMEOUT", DefaultReadinessTimeout)
	if err != nil {
		return serverTimeouts{}, err
	}
	return serverTimeouts{
		read:       readTimeout,
		write:      writeTimeout,
		readHeader: readHeaderTimeout,
		shutdown:   shutdownTimeout,
		readiness:  readinessTimeout,
	}, nil
}

func parseDurationEnvAllowZero(key string, defaultValue time.Duration) (time.Duration, error) {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", key, err)
	}
	if duration < 0 {
		return 0, fmt.Errorf("%s must not be negative", key)
	}
	return duration, nil
}

func loadOptionalCanaryUserID(key string) (string, error) {
	value := os.Getenv(key)
	if value == "" {
		return "", nil
	}
	if len(value) > maxReadinessCanaryUserIDRunes {
		return "", fmt.Errorf("%s must be at most %d ASCII characters", key, maxReadinessCanaryUserIDRunes)
	}
	// Match Terraform's ^[!-~]{1,128}$ validation (printable non-whitespace
	// ASCII) so byte count, Unicode code points, and grapheme clusters agree
	// identically across Terraform and Go.
	for i := 0; i < len(value); i++ {
		if value[i] < '!' || value[i] > '~' {
			return "", fmt.Errorf("%s must contain only printable non-whitespace ASCII characters", key)
		}
	}
	return value, nil
}

func loadReadinessOIDCConfig(environment Environment) (string, string, error) {
	if environment.IsLocal() {
		return "", "", nil
	}
	audience, err := getRequiredHTTPSURL("READINESS_AUDIENCE")
	if err != nil {
		return "", "", err
	}
	subject, err := getRequiredEnv("READINESS_CALLER_SUBJECT")
	if err != nil {
		return "", "", err
	}
	for _, r := range subject {
		if r < '0' || r > '9' {
			return "", "", fmt.Errorf("READINESS_CALLER_SUBJECT must contain only decimal digits")
		}
	}
	return audience, subject, nil
}

func getRequiredHTTPSURL(key string) (string, error) {
	raw, err := getRequiredEnv(key)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return "", fmt.Errorf("%s must be an absolute HTTPS URL without credentials or fragment", key)
	}
	return raw, nil
}

// getRequiredEnv returns the value of an environment variable or an error if it's not set.
func getRequiredEnv(key string) (string, error) {
	value := os.Getenv(key)
	if value == "" {
		return "", fmt.Errorf("required environment variable %s is not set", key)
	}
	return value, nil
}

// parseDurationEnvSeconds parses an environment variable as an integer number of seconds.
// Returns defaultValue if the environment variable is not set.
// Returns an error if the value is set but invalid.
func parseDurationEnvSeconds(key string, defaultValue time.Duration) (time.Duration, error) {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue, nil
	}
	seconds, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", key, err)
	}
	if seconds <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return time.Duration(seconds) * time.Second, nil
}

// parseCommaSeparated splits a comma-separated string, trimming whitespace and filtering empty values.
func parseCommaSeparated(value string) []string {
	if value == "" {
		return nil
	}
	var result []string
	for _, item := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

// ParseLogLevel reads LOG_LEVEL from the environment and returns the corresponding slog.Level.
// Accepts "DEBUG", "INFO", "WARN", "ERROR" (case-insensitive). Defaults to INFO.
func ParseLogLevel() slog.Level {
	var level slog.Level
	if err := level.UnmarshalText([]byte(GetEnvOrDefault("LOG_LEVEL", "INFO"))); err != nil {
		return slog.LevelInfo
	}
	return level
}

// GetEnvOrDefault returns the value of an environment variable or a default value.
// This is exported for use in cmd entry points (e.g., PORT).
func GetEnvOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// ShutdownBudgets splits ShutdownTimeout across the two phases of graceful
// shutdown, which run sequentially: draining in-flight HTTP requests, then
// flushing buffered spans and metrics to Cloud Trace/Monitoring.
//
// Use this instead of handing ShutdownTimeout to both phases. Doing that gave
// each phase the full budget, so together they could run for twice it — past
// Cloud Run's 10s grace period, at which point SIGKILL cut the flush off and
// the shutdown's own telemetry was lost.
func (c *Config) ShutdownBudgets() (drain, flush time.Duration) {
	drain = c.ShutdownTimeout * shutdownDrainNumerator / shutdownDrainDenominator
	return drain, c.ShutdownTimeout - drain
}

// LogAttrs returns slog-friendly attributes for boot-time logging.
// Secrets (Strava credentials, Postgres connection string, OAuth state
// secret) are loaded separately via secrets.LoadFromMount and are
// intentionally NOT part of Config — log only the operational fields
// declared on Config. Returned as []any (slog's variadic shape) rather
// than via a String() method to avoid creating a fmt.Stringer that
// future %v formatting could accidentally invoke.
func (c *Config) LogAttrs() []any {
	return []any{
		"environment", string(c.Environment),
		"gcp_project_id", c.GCPProjectID,
		"firestore_database", c.FirestoreDatabase,
		"frontend_url", c.FrontendURL,
		"auth_callback_url", c.AuthCallbackURL,
		"allowed_origins_count", len(c.AllowedOrigins),
		"read_timeout", c.ReadTimeout,
		"write_timeout", c.WriteTimeout,
		"read_header_timeout", c.ReadHeaderTimeout,
		"shutdown_timeout", c.ShutdownTimeout,
		"readiness_timeout", c.ReadinessTimeout,
		"readiness_audience", c.ReadinessAudience,
		"readiness_canary_configured", c.ReadinessCanaryUserID != "",
		"allowlist_cache_ttl", c.AllowlistCacheTTL,
		"account_deletion_topic", c.AccountDeletionTopic,
		"sign_in_email_configured", c.SignInEmail.From != "",
	}
}
