package spanattr

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

// TestAnalyzer_FlagsBareKeys covers each way a span attribute is set:
// SetAttributes, trace.WithAttributes on span start, the shared StartSpan
// helper, constant keys and attribute.Key methods.
func TestAnalyzer_FlagsBareKeys(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), Analyzer, "flagged")
}

// TestAnalyzer_AcceptsAllowedKeysAndOtherSinks: prefixed and OpenTelemetry
// keys, run-time keys, metric labels and event attributes raise nothing.
func TestAnalyzer_AcceptsAllowedKeysAndOtherSinks(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), Analyzer, "allowed")
}

// TestAnalyzer_FollowsLocalSlices: attributes gathered in a slice literal or
// appended to it in the same function are checked when the slice reaches a
// span, and not when it reaches an event.
func TestAnalyzer_FollowsLocalSlices(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), Analyzer, "local_slices")
}

// TestAnalyzer_SkipsTestFiles: a bare key in a _test.go file raises nothing.
func TestAnalyzer_SkipsTestFiles(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), Analyzer, "skipped_test_file")
}

func TestKeyAllowed(t *testing.T) {
	for key, want := range map[string]bool{
		"desirelines.activity_id": true,
		"db.system.name":          true,
		"enduser.id":              true,
		"messaging.message.id":    true,
		"activity_id":             false,
		"strava.owner_id":         false,
		"desirelines":             false,
		"dbsystem":                false,
	} {
		if got := keyAllowed(key); got != want {
			t.Errorf("keyAllowed(%q) = %v, want %v", key, got, want)
		}
	}
}
