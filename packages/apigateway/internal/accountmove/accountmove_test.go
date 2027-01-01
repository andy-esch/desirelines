package accountmove

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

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

const (
	subscriptions = "/v1/projects/example-dev/subscriptions/desirelines-"
	location      = "projects/example-dev/locations/region"
	services      = "/v2/" + location + "/services"
	jobs          = "/v2/" + location + "/jobs"
	executions    = jobs + "/-/executions"
	schedules     = "/v1/" + location + "/jobs"
	series        = "/v3/projects/example-dev/timeSeries"

	analytics = "/projects/example-dev/datasets/desirelines/tables/activities_guarded_connections"

	held        = `{"state":"ACTIVE"}`
	allServices = `{"services":[{"name":"x/desirelines-dispatcher"},{"name":"x/desirelines-api-gateway"},{"name":"x/desirelines-postgres-writer"},{"name":"x/desirelines-deletion-service"}]}`
)

// fakeCloud answers for held, empty queues with nothing running. An answer replaces
// the default for a path, a path with "?page", or a queue's full name. It rejects any
// request that the real services wouldn't understand.
func fakeCloud(t *testing.T, answers map[string]string) *Cloud {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("a check sent %s %s", r.Method, r.URL.Path)
		}
		key, body := r.URL.Path, `{}`
		switch {
		case key == series:
			key, body = checkQueueRequest(t, r), queueSize(time.Minute, 0, 0)+"}"
		case strings.HasPrefix(key, subscriptions):
			body = held
		case key == services:
			body = allServices
		case key != jobs && key != executions && key != schedules && key != analytics:
			t.Errorf("unexpected path %s", key)
		}
		if page := r.URL.Query().Get("pageToken"); page != "" {
			key += "?" + page
		}
		if answer, ok := answers[key]; ok {
			body = answer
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

func checkQueueRequest(t *testing.T, r *http.Request) string {
	t.Helper()
	query := r.URL.Query()
	queue, ok := strings.CutPrefix(query.Get("filter"), `metric.type="pubsub.googleapis.com/subscription/num_undelivered_messages" AND resource.type="pubsub_subscription" AND resource.labels.subscription_id="`)
	start, startErr := time.Parse(time.RFC3339, query.Get("interval.startTime"))
	end, endErr := time.Parse(time.RFC3339, query.Get("interval.endTime"))
	if !ok || startErr != nil || endErr != nil || end.Sub(start) != backlogWindow || time.Since(end) > time.Minute {
		t.Errorf("queue request = %v", query)
	}
	return strings.TrimSuffix(queue, `"`)
}

// queueSize lists one measurement a minute, newest first.
func queueSize(age time.Duration, sizes ...int) string {
	points := make([]string, len(sizes))
	for i, size := range sizes {
		at := time.Now().UTC().Add(-age - time.Duration(i)*time.Minute).Format(time.RFC3339)
		points[i] = fmt.Sprintf(`{"interval":{"endTime":%q},"value":{"int64Value":"%d"}}`, at, size)
	}
	return `{"timeSeries":[{"points":[` + strings.Join(points, ",") + `]}]`
}

func TestCloudProblems(t *testing.T) {
	const (
		writer  = "desirelines-postgres-writer-dev"
		unknown = writer + " has no recent, complete queue size"
		quiet   = `{"timeSeries":[{"points":[{"value":{"int64Value":"0"}}]}]}`
	)
	type testCase struct {
		answers map[string]string
		want    []string
	}
	cases := map[string]testCase{
		"held and quiet":    {nil, []string{}},
		"detached":          {map[string]string{subscriptions + "postgres-writer-dev": `{"state":"ACTIVE","detached":true}`}, []string{writer + " isn't keeping messages"}},
		"broken":            {map[string]string{subscriptions + "postgres-writer-dev": `{"state":"RESOURCE_ERROR"}`}, []string{writer + " isn't keeping messages"}},
		"just emptied":      {map[string]string{writer: queueSize(time.Minute, 0, 0, 2) + "}"}, []string{writer + " held 2 messages in the last ten minutes"}},
		"no measurement":    {map[string]string{writer: `{}`}, []string{unknown}},
		"empty measurement": {map[string]string{writer: `{"timeSeries":[{"points":[{}]}]}`}, []string{unknown}},
		"undated":           {map[string]string{writer: quiet}, []string{unknown}},
		"stale":             {map[string]string{writer: queueSize(5*time.Minute, 0) + "}"}, []string{unknown}},
		"partial read":      {map[string]string{writer: queueSize(time.Minute, 0) + `,"executionErrors":[{"code":4}]}`}, []string{unknown}},
		"unreachable":       {map[string]string{writer: queueSize(time.Minute, 0) + `,"unreachable":["x"]}`}, []string{unknown}},
		"more pages":        {map[string]string{writer: queueSize(time.Minute, 0) + `,"nextPageToken":"2"}`}, []string{unknown}},

		"wrong region": {map[string]string{services: `{}`}, []string{
			"desirelines-api-gateway isn't in region", "desirelines-deletion-service isn't in region",
			"desirelines-dispatcher isn't in region", "desirelines-postgres-writer isn't in region"}},
		"service deploying": {map[string]string{
			services:            strings.Replace(allServices, `]}`, `],"nextPageToken":"page2"}`, 1),
			services + "?page2": `{"services":[{"name":"x/other","reconciling":true}]}`,
		}, []string{"other is being deployed"}},
		"canary on the old account": {map[string]string{services: strings.Replace(allServices, `api-gateway"`, `api-gateway","template":{"containers":[{"env":[{"name":"READINESS_CANARY_USER_ID","value":"123"}]}]}`, 1)},
			[]string{"the readiness canary reads the old account; turn it off first"}},
		"canary on another account": {map[string]string{services: strings.Replace(allServices, `api-gateway"`, `api-gateway","template":{"containers":[{"env":[{"name":"READINESS_CANARY_USER_ID","value":"456"}]}]}`, 1)}, []string{}},
		"job deploying": {map[string]string{
			jobs:            `{"jobs":[{"name":"x/backfill"}],"nextPageToken":"page2"}`,
			jobs + "?page2": `{"jobs":[{"name":"x/analytics","reconciling":true}]}`,
		}, []string{"analytics is being deployed"}},
		"jobs running": {map[string]string{
			executions:            `{"executions":[{"name":"x/done","completionTime":"2026-01-01T00:00:00Z"},{"name":"x/a"}],"nextPageToken":"page2"}`,
			executions + "?page2": `{"executions":[{"name":"x/b","completionTime":"2026-01-01T00:00:00Z","runningCount":1},{"name":"x/c","completionTime":"2026-01-01T00:00:00Z","reconciling":true}]}`,
		}, []string{"job run a hasn't finished", "job run b hasn't finished", "job run c hasn't finished"}},
		"analytics scheduled": {map[string]string{schedules: `{"jobs":[{"name":"x/desirelines-guarded-analytics","state":"ENABLED"},{"name":"x/readiness","state":"ENABLED"}]}`},
			[]string{"the desirelines-guarded-analytics schedule isn't paused"}},
		"analytics paused":  {map[string]string{schedules: `{"jobs":[{"name":"x/desirelines-guarded-analytics","state":"PAUSED"}]}`}, []string{}},
		"analytics loaded":  {map[string]string{analytics: `{"numRows":"1"}`}, []string{"activities_guarded_connections isn't empty, and a move doesn't update it"}},
		"analytics loading": {map[string]string{analytics: `{"numRows":"0","streamingBuffer":{}}`}, []string{"activities_guarded_connections isn't empty, and a move doesn't update it"}},
	}
	for _, name := range []string{"postgres-writer", "deletion-service", "account-deletion"} {
		cases[name+" delivering"] = testCase{
			map[string]string{subscriptions + name + "-dev": `{"state":"ACTIVE","pushConfig":{"pushEndpoint":"https://example.test"}}`},
			[]string{"desirelines-" + name + "-dev is still delivering"},
		}
	}
	for _, name := range []string{
		"postgres-writer", "postgres-writer-dlq-monitoring", "deletion-service", "deletion-service-dlq-monitoring",
		"account-deletion", "account-deletion-dlq-monitoring", "activity-rows-guarded-writer", "activity-rows-guarded-dlq-monitoring",
	} {
		queue := "desirelines-" + name + "-dev"
		cases[name+" queued"] = testCase{
			map[string]string{queue: queueSize(time.Minute, 1, 0) + "}"},
			[]string{queue + " held 1 messages in the last ten minutes"},
		}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := fakeCloud(t, tc.answers).Problems(t.Context(), "123")
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("problems = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestCloudReportsAFailedRead(t *testing.T) {
	for _, path := range []string{subscriptions + "deletion-service-dev", "desirelines-account-deletion-dev", services, jobs, executions, schedules, analytics} {
		if _, err := fakeCloud(t, map[string]string{path: "error"}).Problems(t.Context(), "123"); err == nil {
			t.Errorf("a failed read of %s passed", path)
		}
	}
}

// Messages that arrive after the switch can wait, but nothing may run.
func TestCloudRunningIgnoresQueues(t *testing.T) {
	const writer = "desirelines-postgres-writer-dev"
	answers := map[string]string{writer: queueSize(time.Minute, 1) + "}"}
	if got, err := fakeCloud(t, answers).Running(t.Context(), "123"); err != nil || len(got) != 0 {
		t.Fatalf("problems = %q, %v", got, err)
	}
	answers[subscriptions+"postgres-writer-dev"] = `{"state":"ACTIVE","pushConfig":{"pushEndpoint":"https://example.test"}}`
	answers[schedules] = `{"jobs":[{"name":"x/desirelines-guarded-analytics","state":"ENABLED"}]}`
	want := []string{writer + " is still delivering", "the desirelines-guarded-analytics schedule isn't paused"}
	if got, err := fakeCloud(t, answers).Running(t.Context(), "123"); err != nil || !slices.Equal(got, want) {
		t.Fatalf("problems = %q, %v; want %q", got, err, want)
	}
}

func TestCloudNeedsAKnownEnvironment(t *testing.T) {
	for _, project := range []string{"", "example", "example-staging", "dev", "prod", "-dev", "-prod", "example-dev/other"} {
		if _, err := NewCloud(t.Context(), project, "region", option.WithoutAuthentication()); err == nil {
			t.Errorf("accepted project %q", project)
		}
	}
}
