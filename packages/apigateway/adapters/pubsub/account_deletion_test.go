package pubsub

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/pubsub/v2/pstest"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func newTestPublisher(t *testing.T) (*AccountDeletionPublisher, *pstest.Server) {
	t.Helper()
	server := pstest.NewServer()
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Logf("close Pub/Sub fake: %v", err)
		}
	})
	conn, err := grpc.NewClient(server.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	client, err := pubsub.NewClient(t.Context(), "demo", option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	return newPublisher(client, "deauth"), server
}

// The deletion service reads the same fixture.
func TestPublishAccountDeletionMatchesTheContract(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "schemas", "test-fixtures", "account_deletion.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want struct {
		Body       json.RawMessage
		Attributes map[string]string
	}
	if parseErr := json.Unmarshal(data, &want); parseErr != nil {
		t.Fatal(parseErr)
	}
	publisher, server := newTestPublisher(t)
	if _, createErr := server.GServer.CreateTopic(t.Context(), &pubsubpb.Topic{Name: "projects/demo/topics/deauth"}); createErr != nil {
		t.Fatal(createErr)
	}

	if publishErr := publisher.PublishAccountDeletion(t.Context(), "app-user"); publishErr != nil {
		t.Fatal(publishErr)
	}
	if closeErr := publisher.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	messages := server.Messages()
	if len(messages) != 1 {
		t.Fatalf("published %d messages", len(messages))
	}
	got := messages[0]
	if got.Attributes["correlation_id"] == "" {
		t.Error("the deletion can't be traced across services")
	}
	delete(got.Attributes, "correlation_id")
	if string(got.Data) != string(want.Body) || !maps.Equal(got.Attributes, want.Attributes) {
		t.Errorf("published %s %v, want %s %v", got.Data, got.Attributes, want.Body, want.Attributes)
	}
}

func TestPublishAccountDeletionReportsFailure(t *testing.T) {
	publisher, _ := newTestPublisher(t) // The topic doesn't exist.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := publisher.PublishAccountDeletion(ctx, "app-user"); err == nil {
		t.Error("a request that was never stored was reported as published")
	}
}

func TestNewAccountDeletionPublisherRequiresATopic(t *testing.T) {
	if _, err := NewAccountDeletionPublisher(t.Context(), "demo", ""); err == nil {
		t.Error("want an error")
	}
}
