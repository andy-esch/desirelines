package accountmove

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"google.golang.org/api/monitoring/v3"
	"google.golang.org/api/option"
	"google.golang.org/api/pubsub/v1"
	"google.golang.org/api/run/v2"
)

const (
	resourcePrefix = "desirelines-"
	// Pub/Sub reports queue sizes every minute, a few minutes late.
	backlogWindow = 10 * time.Minute
)

// Cloud reads one environment's deliveries, jobs and deploys.
type Cloud struct {
	project, region, environment string

	pubsub     *pubsub.Service
	monitoring *monitoring.Service
	run        *run.Service
}

var _ Operations = (*Cloud)(nil)

// NewCloud uses Application Default Credentials. The project must end in its
// environment's name, as resource names do.
func NewCloud(ctx context.Context, project, region string, opts ...option.ClientOption) (*Cloud, error) {
	c := &Cloud{project: project, region: region, environment: project[strings.LastIndex(project, "-")+1:]}
	if c.environment != "dev" && c.environment != "prod" {
		return nil, errors.New("project must end in -dev or -prod")
	}
	var err error
	if c.pubsub, err = pubsub.NewService(ctx, opts...); err != nil {
		return nil, fmt.Errorf("pub/sub client: %w", err)
	}
	if c.monitoring, err = monitoring.NewService(ctx, opts...); err != nil {
		return nil, fmt.Errorf("monitoring client: %w", err)
	}
	if c.run, err = run.NewService(ctx, opts...); err != nil {
		return nil, fmt.Errorf("cloud run client: %w", err)
	}
	return c, nil
}

// Problems lists deliveries that aren't held, queues that aren't empty, and running
// jobs or deploys.
func (c *Cloud) Problems(ctx context.Context) ([]string, error) {
	problems := []string{}
	for _, service := range []string{"postgres-writer", "deletion-service", "account-deletion"} {
		delivery := resourcePrefix + service + "-" + c.environment
		subscription, err := c.pubsub.Projects.Subscriptions.Get("projects/" + c.project + "/subscriptions/" + delivery).Context(ctx).Do()
		if err != nil {
			return nil, fmt.Errorf("read subscription %s: %w", delivery, err)
		}
		// Without an endpoint, Pub/Sub keeps messages until delivery resumes.
		if subscription.PushConfig != nil && subscription.PushConfig.PushEndpoint != "" {
			problems = append(problems, delivery+" is still delivering")
		}
		for _, queue := range []string{delivery, resourcePrefix + service + "-dlq-monitoring-" + c.environment} {
			problem, backlogErr := c.backlog(ctx, queue)
			if backlogErr != nil {
				return nil, backlogErr
			}
			if problem != "" {
				problems = append(problems, problem)
			}
		}
	}
	running, err := c.running(ctx)
	return append(problems, running...), err
}

// backlog treats a missing measurement as a problem, never as an empty queue.
func (c *Cloud) backlog(ctx context.Context, subscription string) (string, error) {
	now := time.Now().UTC()
	response, err := c.monitoring.Projects.TimeSeries.List("projects/" + c.project).Context(ctx).
		Filter(`metric.type="pubsub.googleapis.com/subscription/num_undelivered_messages" AND resource.labels.subscription_id="` + subscription + `"`).
		IntervalStartTime(now.Add(-backlogWindow).Format(time.RFC3339)).IntervalEndTime(now.Format(time.RFC3339)).Do()
	if err != nil {
		return "", fmt.Errorf("read queue size of %s: %w", subscription, err)
	}
	if len(response.TimeSeries) != 1 || len(response.TimeSeries[0].Points) == 0 {
		return subscription + " has no recent queue size", nil
	}
	latest := response.TimeSeries[0].Points[0].Value // Newest first.
	if latest == nil || latest.Int64Value == nil {
		return subscription + " has no recent queue size", nil
	}
	if *latest.Int64Value != 0 {
		return fmt.Sprintf("%s holds %d messages", subscription, *latest.Int64Value), nil
	}
	return "", nil
}

func (c *Cloud) running(ctx context.Context) ([]string, error) {
	problems := []string{}
	location := "projects/" + c.project + "/locations/" + c.region
	err := c.run.Projects.Locations.Services.List(location).Pages(ctx, func(page *run.GoogleCloudRunV2ListServicesResponse) error {
		for _, service := range page.Services {
			if service.Reconciling {
				problems = append(problems, path.Base(service.Name)+" is being deployed")
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	// "-" covers every job.
	err = c.run.Projects.Locations.Jobs.Executions.List(location+"/jobs/-").Pages(ctx, func(page *run.GoogleCloudRunV2ListExecutionsResponse) error {
		for _, execution := range page.Executions {
			if execution.CompletionTime == "" {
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
