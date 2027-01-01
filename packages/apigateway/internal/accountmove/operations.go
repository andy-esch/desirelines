package accountmove

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/api/bigquery/v2"
	"google.golang.org/api/cloudscheduler/v1"
	"google.golang.org/api/monitoring/v3"
	"google.golang.org/api/option"
	"google.golang.org/api/pubsub/v1"
	"google.golang.org/api/run/v2"
)

const (
	resourcePrefix = "desirelines-"
	dataset        = "desirelines"
	// Pub/Sub reports queue sizes every minute, up to a few minutes late. An idle queue
	// reports zero.
	backlogWindow = 10 * time.Minute
	maxBacklogAge = 4 * time.Minute
)

// Cloud reads one environment's deliveries, jobs and deploys.
type Cloud struct {
	project, region, environment string

	pubsub     *pubsub.Service
	monitoring *monitoring.Service
	run        *run.Service
	scheduler  *cloudscheduler.Service
	bigquery   *bigquery.Service
}

var _ Operations = (*Cloud)(nil)

var projectPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*[a-z0-9]-(dev|prod)$`)

// environmentOf returns the name that the project and its resources end in.
func environmentOf(project string) (string, error) {
	match := projectPattern.FindStringSubmatch(project)
	if match == nil {
		return "", errors.New("project must end in -dev or -prod")
	}
	return match[1], nil
}

// NewCloud uses Application Default Credentials.
func NewCloud(ctx context.Context, project, region string, opts ...option.ClientOption) (*Cloud, error) {
	environment, err := environmentOf(project)
	if err != nil {
		return nil, err
	}
	c := &Cloud{project: project, region: region, environment: environment}
	if c.pubsub, err = pubsub.NewService(ctx, opts...); err != nil {
		return nil, fmt.Errorf("pub/sub client: %w", err)
	}
	if c.monitoring, err = monitoring.NewService(ctx, opts...); err != nil {
		return nil, fmt.Errorf("monitoring client: %w", err)
	}
	if c.run, err = run.NewService(ctx, opts...); err != nil {
		return nil, fmt.Errorf("cloud run client: %w", err)
	}
	if c.scheduler, err = cloudscheduler.NewService(ctx, opts...); err != nil {
		return nil, fmt.Errorf("cloud scheduler client: %w", err)
	}
	if c.bigquery, err = bigquery.NewService(ctx, opts...); err != nil {
		return nil, fmt.Errorf("bigquery client: %w", err)
	}
	return c, nil
}

// Services whose deliveries write or delete an account's rows.
var heldServices = []string{"postgres-writer", "deletion-service", "account-deletion"}

// Problems lists everything that Running does, and queues that aren't empty. The BigQuery
// subscription activities-live-writer isn't here: it stores the athlete ID, which a move
// keeps.
func (c *Cloud) Problems(ctx context.Context, oldUID string) ([]string, error) {
	problems, err := c.Running(ctx, oldUID)
	if err != nil {
		return nil, err
	}
	queues := []string{"activity-rows-guarded-writer", "activity-rows-guarded-dlq-monitoring"}
	for _, service := range heldServices {
		queues = append(queues, service, service+"-dlq-monitoring")
	}
	for _, queue := range queues {
		problem, backlogErr := c.backlog(ctx, c.subscription(queue))
		if backlogErr != nil {
			return nil, backlogErr
		}
		problems = append(problems, problem...)
	}
	return problems, nil
}

// Running lists deliveries that aren't held, unfinished jobs or deploys, and work or
// analytics that would use the old UID.
func (c *Cloud) Running(ctx context.Context, oldUID string) ([]string, error) {
	problems := []string{}
	for _, service := range heldServices {
		problem, err := c.held(ctx, c.subscription(service))
		if err != nil {
			return nil, err
		}
		problems = append(problems, problem...)
	}
	for _, check := range []func(context.Context, string) ([]string, error){c.services, c.jobs, c.schedule, c.analytics} {
		found, err := check(ctx, oldUID)
		if err != nil {
			return nil, err
		}
		problems = append(problems, found...)
	}
	return problems, nil
}

func (c *Cloud) subscription(name string) string {
	return resourcePrefix + name + "-" + c.environment
}

// held requires a working subscription without an endpoint. Pub/Sub keeps its
// messages until delivery resumes. A detached one keeps nothing.
func (c *Cloud) held(ctx context.Context, name string) ([]string, error) {
	subscription, err := c.pubsub.Projects.Subscriptions.Get("projects/" + c.project + "/subscriptions/" + name).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("read subscription %s: %w", name, err)
	}
	if subscription.Detached || subscription.State != "ACTIVE" {
		return []string{name + " isn't keeping messages"}, nil
	}
	if subscription.PushConfig != nil && subscription.PushConfig.PushEndpoint != "" {
		return []string{name + " is still delivering"}, nil
	}
	return nil, nil
}

// backlog requires every recent measurement to be zero. The count includes messages
// being handled. Old, missing or partial measurements are problems, never empty queues.
func (c *Cloud) backlog(ctx context.Context, name string) ([]string, error) {
	now := time.Now().UTC()
	response, err := c.monitoring.Projects.TimeSeries.List("projects/" + c.project).Context(ctx).
		Filter(`metric.type="pubsub.googleapis.com/subscription/num_undelivered_messages" AND resource.type="pubsub_subscription" AND resource.labels.subscription_id="` + name + `"`).
		IntervalStartTime(now.Add(-backlogWindow).Format(time.RFC3339)).IntervalEndTime(now.Format(time.RFC3339)).Do()
	if err != nil {
		return nil, fmt.Errorf("read queue size of %s: %w", name, err)
	}
	unknown := []string{name + " has no recent, complete queue size"}
	if len(response.TimeSeries) != 1 || len(response.TimeSeries[0].Points) == 0 ||
		len(response.ExecutionErrors) > 0 || len(response.Unreachable) > 0 || response.NextPageToken != "" {
		return unknown, nil
	}
	for i, point := range response.TimeSeries[0].Points { // Newest first.
		if point.Value == nil || point.Value.Int64Value == nil || (i == 0 && !recent(point.Interval, now)) {
			return unknown, nil
		}
		if count := *point.Value.Int64Value; count != 0 {
			return []string{fmt.Sprintf("%s held %d messages in the last ten minutes", name, count)}, nil
		}
	}
	return nil, nil
}

func recent(interval *monitoring.TimeInterval, now time.Time) bool {
	if interval == nil {
		return false
	}
	measured, err := time.Parse(time.RFC3339, interval.EndTime)
	return err == nil && now.Sub(measured) <= maxBacklogAge
}

func (c *Cloud) location() string {
	return "projects/" + c.project + "/locations/" + c.region
}

// services also proves that the region is right: a wrong one lists nothing.
func (c *Cloud) services(ctx context.Context, oldUID string) ([]string, error) {
	problems := []string{}
	missing := map[string]bool{"dispatcher": true, "api-gateway": true, "postgres-writer": true, "deletion-service": true}
	err := c.run.Projects.Locations.Services.List(c.location()).Pages(ctx, func(page *run.GoogleCloudRunV2ListServicesResponse) error {
		for _, service := range page.Services {
			name := path.Base(service.Name)
			delete(missing, strings.TrimPrefix(name, resourcePrefix))
			if service.Reconciling {
				problems = append(problems, name+" is being deployed")
			}
			if canaryUser(service) == oldUID {
				problems = append(problems, "the readiness canary reads the old account; turn it off first")
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	for _, name := range slices.Sorted(maps.Keys(missing)) {
		problems = append(problems, resourcePrefix+name+" isn't in "+c.region)
	}
	return problems, nil
}

func canaryUser(service *run.GoogleCloudRunV2Service) string {
	if service.Template == nil {
		return ""
	}
	for _, container := range service.Template.Containers {
		for _, variable := range container.Env {
			if variable.Name == "READINESS_CANARY_USER_ID" {
				return variable.Value
			}
		}
	}
	return ""
}

func (c *Cloud) jobs(ctx context.Context, _ string) ([]string, error) {
	problems := []string{}
	err := c.run.Projects.Locations.Jobs.List(c.location()).Pages(ctx, func(page *run.GoogleCloudRunV2ListJobsResponse) error {
		for _, job := range page.Jobs {
			if job.Reconciling {
				problems = append(problems, path.Base(job.Name)+" is being deployed")
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	// "-" covers every job.
	err = c.run.Projects.Locations.Jobs.Executions.List(c.location()+"/jobs/-").Pages(ctx, func(page *run.GoogleCloudRunV2ListExecutionsResponse) error {
		for _, execution := range page.Executions {
			if execution.CompletionTime == "" || execution.Reconciling || execution.RunningCount > 0 {
				problems = append(problems, "job run "+path.Base(execution.Name)+" hasn't finished")
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list job runs: %w", err)
	}
	return problems, nil
}

// schedule finds a timer that could start the guarded analytics job during a move.
func (c *Cloud) schedule(ctx context.Context, _ string) ([]string, error) {
	problems := []string{}
	err := c.scheduler.Projects.Locations.Jobs.List(c.location()).Pages(ctx, func(page *cloudscheduler.ListJobsResponse) error {
		for _, job := range page.Jobs {
			if name := path.Base(job.Name); name == resourcePrefix+"guarded-analytics" && job.State != "PAUSED" {
				problems = append(problems, "the "+name+" schedule isn't paused")
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list schedules: %w", err)
	}
	return problems, nil
}

// analytics refuses a move once guarded analytics holds connections. They name UIDs,
// and a move doesn't rewrite them.
func (c *Cloud) analytics(ctx context.Context, _ string) ([]string, error) {
	const name = "activities_guarded_connections"
	table, err := c.bigquery.Tables.Get(c.project, dataset, name).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("read table %s: %w", name, err)
	}
	if table.NumRows > 0 || table.StreamingBuffer != nil {
		return []string{name + " isn't empty, and a move doesn't update it"}, nil
	}
	return nil, nil
}
