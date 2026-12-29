// Package pubsub publishes the gateway's account deletion requests.
package pubsub

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	"cloud.google.com/go/pubsub/v2"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/accountdeletion"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// AccountDeletionPublisher sends account deletion requests to the topic that the
// deletion service consumes.
type AccountDeletionPublisher struct {
	client    *pubsub.Client
	publisher *pubsub.Publisher
}

var _ accountdeletion.Publisher = (*AccountDeletionPublisher)(nil)

// NewAccountDeletionPublisher connects to a topic in the given project.
func NewAccountDeletionPublisher(ctx context.Context, projectID, topic string) (*AccountDeletionPublisher, error) {
	if projectID == "" || topic == "" {
		return nil, errors.New("account deletion publisher: project and topic are required")
	}
	client, err := pubsub.NewClient(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("create Pub/Sub client: %w", err)
	}
	return newPublisher(client, topic), nil
}

func newPublisher(client *pubsub.Client, topic string) *AccountDeletionPublisher {
	return &AccountDeletionPublisher{client: client, publisher: client.Publisher(topic)}
}

// PublishAccountDeletion returns nil once Pub/Sub has stored the request.
func (p *AccountDeletionPublisher) PublishAccountDeletion(ctx context.Context, uid string) error {
	attributes := map[string]string{
		"account_deletion_version": "1",
		"account_deletion_uid":     uid,
		"correlation_id":           cmp.Or(gcplog.CorrelationIDFromContext(ctx), rand.Text()),
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(attributes))
	_, err := p.publisher.Publish(ctx, &pubsub.Message{Data: []byte("{}"), Attributes: attributes}).Get(ctx)
	if err != nil {
		return fmt.Errorf("publish account deletion: %w", err)
	}
	return nil
}

// Close flushes pending requests and closes the connection.
func (p *AccountDeletionPublisher) Close() error {
	p.publisher.Stop()
	if err := p.client.Close(); err != nil {
		return fmt.Errorf("close Pub/Sub client: %w", err)
	}
	return nil
}
