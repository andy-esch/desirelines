// Package config provides sport configuration management for the API Gateway.
//
// # Design: Singleton Loading + Dependency Injection for Usage
//
// This package uses a two-layer approach:
//
//  1. Loading layer: LoadSportConfig() uses sync.Once to load config exactly once.
//     This is appropriate because sport config is application-wide, immutable after
//     startup, and expensive to parse/validate.
//
//  2. Usage layer: Handlers and business logic receive *SportConfig via constructor
//     injection (see activities.NewHandler). This enables proper testing and avoids
//     hidden dependencies in business logic.
//
// For testing:
//   - Unit tests that need custom configs use NewSportConfig() directly
//   - Handler tests create configs and inject them via constructors
//   - The sync.Once doesn't affect test isolation because handlers use injected instances
package config

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"

	"github.com/go-playground/validator/v10"
)

// UnknownSportCategory is the fallback category returned when a Strava sport_type
// has no explicit mapping in sport_types.json. The catch-all keeps unmapped
// activities visible in the UI ("Other") instead of silently dropping them.
//
// Operators are alerted via the "Unknown Strava sport_type detected" log-based
// metric (see terraform/modules/desirelines/monitoring.tf). When the alert fires,
// add the upstream sport to schemas/sports/sport_types.json so it lands in its
// proper category.
const UnknownSportCategory = "other"

// unknownSportLogMessage is the human-readable log message for unmapped
// sport_type values. It is NO LONGER what the metric keys off (see
// unknownSportLogEvent), so it can be reworded freely.
const unknownSportLogMessage = "Unknown Strava sport_type detected"

// unknownSportLogEvent is the stable structured "event" field the GCP
// log-based metric (terraform/modules/desirelines/monitoring.tf) filters on:
// jsonPayload.event="unknown_sport_type". Keying the metric on this machine
// field instead of the prose message means a reworded message can't silently
// break the alert. It is a MONITORING CONTRACT — keep byte-identical with the
// terraform filter; pinned by TestGetCategoryForStravaType_UnknownLogsWarning.
const unknownSportLogEvent = "unknown_sport_type"

//go:embed sport_types.json
var embeddedSportConfig []byte

const stravaSportTypeVocabulary = "strava.sport_type"

// SportTypeMapping associates values in one input vocabulary with a category.
// Currently only Strava sport_type is supported. These specific values match
// the database's 'sport' column, not its broad/deprecated Strava 'type' column.
// ExcludedTypes carves specific values out of Types for both forward
// (GetStravaTypes) and reverse (GetCategoryForStravaType) categorization while
// still being projected onto the public /v1/sports/config response.
type SportTypeMapping struct {
	Types         []string `json:"types" validate:"required,min=1,dive,required"`
	ExcludedTypes []string `json:"excludedTypes"`
}

// SportCategory defines a Desirelines-owned category with vocabulary mappings.
// Additional vocabularies require explicit loader/adapter support when added.
type SportCategory struct {
	SportMetadata
	Mappings map[string]SportTypeMapping `json:"mappings" validate:"required,min=1,dive,keys,eq=strava.sport_type,endkeys"`
}

// SportMetadata is shared by the internal registry and public config response.
// It describes the Desirelines category independently of incoming vocabularies.
type SportMetadata struct {
	DisplayName   string   `json:"displayName" validate:"required"`
	PrimaryMetric string   `json:"primaryMetric" validate:"required"`
	Metrics       []string `json:"metrics" validate:"required,min=1"`
	HasDistance   bool     `json:"hasDistance"`
	HasElevation  bool     `json:"hasElevation"`
	// DangerPace is the optional sustainable-pace limit used by the frontend's
	// "danger zone" rendering. Loaded and passed through verbatim; the apigateway
	// does not interpret it.
	DangerPace *DangerPace `json:"dangerPace,omitempty"`
	// GoalDefaults is optional per-sport goal tuning (increment / rounding /
	// default / chart intervals) used by the frontend's metric-config layer.
	// Loaded and passed through verbatim; the apigateway does not interpret it.
	GoalDefaults *GoalDefaults `json:"goalDefaults,omitempty"`
}

// DangerPace expresses a daily pace ceiling in human-readable units. The web
// client converts it to the user's preferred display unit before comparing.
type DangerPace struct {
	ValuePerDay float64 `json:"valuePerDay" validate:"required"`
	Unit        string  `json:"unit" validate:"required"`
	// WarnAtFraction is the optional fraction of the threshold at which the
	// frontend's pacing chart starts showing the "danger zone" overlay
	// (defaults to 0.75 when omitted). Loaded and passed through verbatim, but
	// range-validated at startup so a misconfigured registry fails fast.
	WarnAtFraction *float64 `json:"warnAtFraction,omitempty" validate:"omitempty,gte=0,lte=1"`
}

// GoalDefaults is optional per-sport goal tuning consumed by the frontend. Each
// field is optional and inherits the base metric config when omitted. Loaded
// and passed through verbatim; the apigateway does not interpret it.
type GoalDefaults struct {
	Increment    *float64 `json:"increment,omitempty"`
	Rounding     *float64 `json:"rounding,omitempty"`
	DefaultValue *float64 `json:"defaultValue,omitempty"`
	// A present empty list overrides the frontend's inherited thresholds.
	ChartIntervals *[]ChartInterval `json:"chartIntervals,omitempty"`
}

// ChartInterval is one Y-axis tick threshold. A nil Max marks the catch-all
// top bucket (JSON has no Infinity; the frontend restores it).
type ChartInterval struct {
	Max      *float64 `json:"max,omitempty"`
	Interval float64  `json:"interval"`
}

// SportConfigData is a config that holds the sport config version and
//
//	the valid sport categories the application can serve
type SportConfigData struct {
	Version         string                   `json:"version" validate:"required"`
	SportCategories map[string]SportCategory `json:"sportCategories" validate:"required,min=1,dive"`
}

// The public version-1.0 response remains stable while the internal registry
// evolves, preserving stravaTypes and excludedTypes in the API contract.
type sportCategoryResponse struct {
	SportMetadata
	StravaTypes   []string `json:"stravaTypes"`
	ExcludedTypes []string `json:"excludedTypes"`
}

type sportConfigResponse struct {
	Version         string                           `json:"version"`
	SportCategories map[string]sportCategoryResponse `json:"sportCategories"`
}

// SportConfig contains the data as a SportConfigData struct
type SportConfig struct {
	data SportConfigData
	// effectiveTypes maps each category name to its Strava sport_type values
	// after applying ExcludedTypes. Built at load time so forward query filters
	// (GetStravaTypes) and reverse categorization (reverseMap) always agree.
	effectiveTypes map[string][]string
	// reverseMap maps Strava sport_type values to category names.
	// Built at load time for O(1) lookups. E.g., "Ride" → "cycling".
	reverseMap map[string]string
	// apiJSON caches the compatible public response, not the internal registry.
	apiJSON []byte
	// unknownSeen deduplicates the WARNING log emitted by
	// GetCategoryForStravaType so a single unmapped sport_type doesn't spam
	// logs across a request burst. Cleared with the process — Cloud Run
	// recycling naturally re-arms the dedup, which is exactly what the
	// log-based alert wants (one fresh sighting per restart).
	unknownSeen sync.Map
}

// Package-level state for singleton loading pattern.
// These are only used by LoadSportConfig() - business logic receives *SportConfig
// via dependency injection and doesn't access these directly.
var (
	sportConfig     *SportConfig
	sportConfigErr  error
	sportConfigOnce sync.Once
	validate        = validator.New()
)

// SupportedConfigVersions is a list of supported versions
var SupportedConfigVersions = []string{"2.0"}

// LoadSportConfig loads available application SportConfig
// Uses sync.Once to ensure it's only loaded once in production
func LoadSportConfig(configPath string) (*SportConfig, error) {
	sportConfigOnce.Do(func() {
		sportConfig, sportConfigErr = NewSportConfig(configPath)
	})
	return sportConfig, sportConfigErr
}

// NewSportConfig creates a new SportConfig instance from a file or embedded default.
// Exposed for testing to allow creating isolated config instances.
func NewSportConfig(configPath string) (*SportConfig, error) {
	var data []byte
	var err error

	// If path provided, use it (for testing with custom configs)
	// Otherwise, use embedded config
	if configPath != "" {
		// Use file system path (for development/testing with custom configs)
		// #nosec G304 - configPath is a known configuration file path
		data, err = os.ReadFile(configPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read sport config: %w", err)
		}
	} else {
		// Use embedded config (production default)
		if len(embeddedSportConfig) == 0 {
			return nil, fmt.Errorf("embedded sport config not available and no path provided")
		}
		data = embeddedSportConfig
	}

	var configData SportConfigData
	err = json.Unmarshal(data, &configData)
	if err != nil {
		return nil, fmt.Errorf("failed to parse sport config: %w", err)
	}

	// Validate schema with struct tags
	err = validate.Struct(configData)
	if err != nil {
		return nil, fmt.Errorf("invalid sport config schema: %w", err)
	}

	// Validate version (fail fast)
	if !slices.Contains(SupportedConfigVersions, configData.Version) {
		return nil, fmt.Errorf(
			"unsupported sport config version: %s (supports: %v). "+
				"Update application code or rollback config version",
			configData.Version, SupportedConfigVersions,
		)
	}

	// Build effective forward type lists and reverse lookup map:
	// Strava sport_type → category name.
	//
	// A category's ExcludedTypes carve values out of its own Types list so
	// excluded values neither match GetStravaTypes nor reverse-map to this
	// category (allowing another category to claim them, or letting them fall
	// back to UnknownSportCategory). Fail fast if a sport_type maps to more
	// than one category after exclusions: map range order is randomized per
	// process, so a collision would otherwise resolve nondeterministically
	// across restarts.
	effectiveTypes := make(map[string][]string, len(configData.SportCategories))
	reverseMap := make(map[string]string)
	for categoryName := range configData.SportCategories {
		// Index the map for just the mapping we need rather than ranging the
		// value: `k, v := range` would copy the whole SportCategory struct each
		// iteration (gocritic rangeValCopy) now that it carries optional config.
		mapping := configData.SportCategories[categoryName].Mappings[stravaSportTypeVocabulary]
		filtered := make([]string, 0, len(mapping.Types))
		for _, stravaType := range mapping.Types {
			if slices.Contains(mapping.ExcludedTypes, stravaType) {
				continue
			}
			if existing, dup := reverseMap[stravaType]; dup {
				return nil, fmt.Errorf(
					"invalid sport config: sport_type %q maps to multiple categories "+
						"(%q and %q); each sport_type must belong to exactly one category",
					stravaType, existing, categoryName,
				)
			}
			reverseMap[stravaType] = categoryName
			filtered = append(filtered, stravaType)
		}
		if len(filtered) == 0 {
			return nil, fmt.Errorf(
				"invalid sport config: category %q has no effective sport_type values after applying excludedTypes",
				categoryName,
			)
		}
		effectiveTypes[categoryName] = filtered
	}

	response := sportConfigResponse{
		Version:         "1.0",
		SportCategories: make(map[string]sportCategoryResponse, len(configData.SportCategories)),
	}
	for categoryName := range configData.SportCategories {
		category := configData.SportCategories[categoryName]
		mapping := category.Mappings[stravaSportTypeVocabulary]
		// Exclusions are optional in the registry but always an array publicly.
		excludedTypes := mapping.ExcludedTypes
		if excludedTypes == nil {
			excludedTypes = []string{}
		}
		response.SportCategories[categoryName] = sportCategoryResponse{
			SportMetadata: category.SportMetadata,
			StravaTypes:   effectiveTypes[categoryName],
			ExcludedTypes: excludedTypes,
		}
	}
	apiJSON, err := json.Marshal(response)
	if err != nil {
		return nil, fmt.Errorf("failed to encode public sport config: %w", err)
	}
	return &SportConfig{
		data:           configData,
		effectiveTypes: effectiveTypes,
		reverseMap:     reverseMap,
		apiJSON:        apiJSON,
	}, nil
}

// ListSports returns all available sports
func (c *SportConfig) ListSports() []string {
	sports := make([]string, 0, len(c.data.SportCategories))
	for sport := range c.data.SportCategories {
		sports = append(sports, sport)
	}
	return sports
}

// GetStravaTypes returns the effective Strava sport_type values that map to a
// category (Types minus ExcludedTypes). For example, "cycling" returns
// ["Ride", "VirtualRide", ...]. Returns nil if the category doesn't exist.
func (c *SportConfig) GetStravaTypes(category string) []string {
	return c.effectiveTypes[category]
}

// GetCategoryForStravaType returns the category name for a Strava sport_type value.
// For example, "Ride" returns "cycling", "TrailRun" returns "running".
//
// When the sport_type has no mapping (e.g., Strava added a new SportType enum
// value upstream that we haven't registered yet), it returns
// [UnknownSportCategory] ("other") and emits a structured WARNING log so the
// log-based metric "${var.project_name}_${var.environment}_unknown_sport_type"
// can fire an alert. The warning is deduplicated per-process (sync.Map) to
// avoid log spam from request bursts referencing the same unmapped type.
func (c *SportConfig) GetCategoryForStravaType(stravaType string) string {
	if category, ok := c.reverseMap[stravaType]; ok {
		return category
	}
	if stravaType == "" {
		// Empty input is not a real Strava sport_type — bucket it as "other"
		// without logging (would be noisy if a column ever lands NULL).
		return UnknownSportCategory
	}
	if _, loaded := c.unknownSeen.LoadOrStore(stravaType, struct{}{}); !loaded {
		slog.Default().Warn(unknownSportLogMessage,
			"event", unknownSportLogEvent,
			"unmapped_sport_type", stravaType,
			"fallback_category", UnknownSportCategory,
		)
	}
	return UnknownSportCategory
}

// APIJSON returns the cached version-1.0 public config response.
func (c *SportConfig) APIJSON() []byte {
	return c.apiJSON
}
