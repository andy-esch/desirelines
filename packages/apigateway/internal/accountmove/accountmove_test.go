package accountmove

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"google.golang.org/api/option"
)

func TestPairValidation(t *testing.T) {
	if err := (Pair{"123", "aB3xYz"}).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, pair := range []Pair{{}, {"123", ""}, {"", "aB3xYz"}, {"aB3xYz", "123"}, {"123", "123"}, {"123", "456"}, {"0123", "aB3xYz"}, {"123", "a/b"}} {
		if pair.Validate() == nil {
			t.Errorf("accepted %+v", pair)
		}
	}
}

// fakeCloud answers for held, empty queues with nothing running, except where a
// path or subscription has its own answer.
func fakeCloud(t *testing.T, answers map[string]string) *Cloud {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("a check sent %s %s", r.Method, r.URL.Path)
		}
		body := `{}`
		if strings.HasSuffix(r.URL.Path, "/timeSeries") {
			body = queueSize("0")
		}
		for match, answer := range answers {
			if strings.HasSuffix(r.URL.Path, match) || strings.Contains(r.URL.Query().Get("filter"), `"`+match+`"`) {
				body = answer
			}
		}
		if body == "error" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprint(w, body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	cloud, err := NewCloud(t.Context(), "example-dev", "region", option.WithEndpoint(server.URL), option.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return cloud
}

func queueSize(size string) string {
	return `{"timeSeries":[{"points":[{"value":{"int64Value":"` + size + `"}},{"value":{"int64Value":"7"}}]}]}`
}

func TestCloudProblems(t *testing.T) {
	const writer = "desirelines-postgres-writer-dev"
	for name, tc := range map[string]struct {
		answers map[string]string
		want    []string
	}{
		"held and quiet":    {nil, []string{}},
		"delivering":        {map[string]string{"/subscriptions/" + writer: `{"pushConfig":{"pushEndpoint":"https://example.test"}}`}, []string{writer + " is still delivering"}},
		"queued":            {map[string]string{writer: queueSize("2")}, []string{writer + " holds 2 messages"}},
		"failed deletion":   {map[string]string{"desirelines-account-deletion-dlq-monitoring-dev": queueSize("1")}, []string{"desirelines-account-deletion-dlq-monitoring-dev holds 1 messages"}},
		"no measurement":    {map[string]string{writer: `{}`}, []string{writer + " has no recent queue size"}},
		"empty measurement": {map[string]string{writer: `{"timeSeries":[{"points":[{}]}]}`}, []string{writer + " has no recent queue size"}},
		"deploying":         {map[string]string{"/services": `{"services":[{"name":"x/services/api","reconciling":true},{"name":"x/services/web"}]}`}, []string{"api is being deployed"}},
		"backfill running":  {map[string]string{"/executions": `{"executions":[{"name":"x/executions/backfill-1"},{"name":"x/executions/backfill-0","completionTime":"2026-01-01T00:00:00Z"}]}`}, []string{"job run backfill-1 hasn't finished"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := fakeCloud(t, tc.answers).Problems(t.Context())
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("problems = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestCloudReportsAFailedRead(t *testing.T) {
	for _, path := range []string{"/subscriptions/desirelines-deletion-service-dev", "/timeSeries", "/services", "/executions"} {
		if _, err := fakeCloud(t, map[string]string{path: "error"}).Problems(t.Context()); err == nil {
			t.Errorf("a failed read of %s passed", path)
		}
	}
}

func TestCloudNeedsAKnownEnvironment(t *testing.T) {
	for _, project := range []string{"", "example", "example-staging"} {
		if _, err := NewCloud(t.Context(), project, "region", option.WithoutAuthentication()); err == nil {
			t.Errorf("accepted project %q", project)
		}
	}
}
