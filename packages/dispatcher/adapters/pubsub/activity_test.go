package pubsub

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	webhookproto "github.com/andy-esch/desirelines/packages/dispatcher/adapters/proto"
	"github.com/andy-esch/desirelines/packages/dispatcher/ports"
	"github.com/andy-esch/desirelines/packages/dispatcher/types/generated"
)

func activityForPublishTest() (*generated.EnrichedEvent, ports.CredentialOwner) {
	owner := ports.CredentialOwner{UID: "app-test", Subject: 98765, Generation: "2026-12-03T00:00:00.123456789Z"}
	return &generated.EnrichedEvent{Event: &generated.WebhookEvent{
		ObjectId: 12345678, OwnerId: owner.Subject, EventTime: 1730000000, SubscriptionId: 12345,
		AspectType: generated.AspectType_ASPECT_TYPE_DELETE, ObjectType: generated.ObjectType_OBJECT_TYPE_ACTIVITY,
	}}, owner
}

func readActivityAttributeFixture(t *testing.T) map[string]string {
	t.Helper()
	path := filepath.Join("..", "..", "..", "..", "schemas", "test-fixtures", "activity_ownership.json")
	data, readErr := os.ReadFile(path) //nolint:gosec // Repository fixture relative to this test.
	if readErr != nil {
		t.Fatal(readErr)
	}
	var want map[string]string
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	return want
}

func TestPublishActivityCarriesCapturedBinding(t *testing.T) {
	want := readActivityAttributeFixture(t)
	want["correlation_id"], want["dispatcher_received_at_unix_ms"] = "activity-test", "1234"

	for _, aspect := range []generated.AspectType{
		generated.AspectType_ASPECT_TYPE_CREATE,
		generated.AspectType_ASPECT_TYPE_UPDATE,
		generated.AspectType_ASPECT_TYPE_DELETE,
	} {
		t.Run(webhookproto.AspectTypeToString(aspect), func(t *testing.T) {
			p, server := newTestPublisher(t)
			var logs bytes.Buffer
			p.logger = slog.New(slog.NewJSONHandler(&logs, nil))
			event, owner := activityForPublishTest()
			event.Event.AspectType = aspect
			if aspect == generated.AspectType_ASPECT_TYPE_CREATE {
				event.RawActivity = []byte(`{"id":12345678,"athlete":{"id":98765}}`)
			}
			body, encodeErr := webhookproto.ToEnrichedJSON(event)
			if encodeErr != nil {
				t.Fatal(encodeErr)
			}
			ctx := WithWebhookReceivedAt(context.Background(), time.UnixMilli(1234))
			if err := p.Publish(ctx, event, owner, "activity-test"); err != nil {
				t.Fatal(err)
			}
			messages := server.Messages()
			if len(messages) != 1 || !bytes.Equal(messages[0].Data, body) {
				t.Fatal("publisher did not preserve the activity body")
			}
			if !maps.Equal(messages[0].Attributes, want) {
				t.Fatalf("attributes = %v, want %v", messages[0].Attributes, want)
			}
			entry := json.NewDecoder(&logs)
			assertPublishLog(t, entry, messages[0].ID, "activity_owner_version", want["activity_owner_version"])
		})
	}
}

func TestPublishActivityRowCarriesCapturedBinding(t *testing.T) {
	p, server := newTestPublisher(t)
	_, owner := activityForPublishTest()
	body := []byte{0, 128, 255} // The publisher treats the serialized row as opaque.
	ctx := WithWebhookReceivedAt(context.Background(), time.UnixMilli(1234))
	if err := p.PublishActivityRow(ctx, body, owner, "analytics-test"); err != nil {
		t.Fatal(err)
	}
	owner.Generation = ""
	if err := p.PublishActivityRow(ctx, body, owner, "analytics-test"); err == nil {
		t.Fatal("accepted an activity row without a generation")
	}
	messages := server.Messages()
	if len(messages) != 1 || !bytes.Equal(messages[0].Data, body) {
		t.Fatal("publisher did not preserve the bound activity row")
	}
	want := readActivityAttributeFixture(t)
	want["correlation_id"], want["dispatcher_received_at_unix_ms"] = "analytics-test", "1234"
	if !maps.Equal(messages[0].Attributes, want) {
		t.Fatalf("attributes = %v, want %v", messages[0].Attributes, want)
	}
}

func TestPublishRejectsUnboundActivity(t *testing.T) {
	p, server := newTestPublisher(t)
	for _, test := range []struct {
		name   string
		mutate func(*generated.EnrichedEvent, *ports.CredentialOwner)
	}{
		{"empty generation", func(_ *generated.EnrichedEvent, owner *ports.CredentialOwner) { owner.Generation = "" }},
		{"wrong owner", func(event *generated.EnrichedEvent, _ *ports.CredentialOwner) { event.Event.OwnerId++ }},
		{"missing event", func(event *generated.EnrichedEvent, _ *ports.CredentialOwner) { event.Event = nil }},
		{"invalid activity ID", func(event *generated.EnrichedEvent, _ *ports.CredentialOwner) { event.Event.ObjectId = 0 }},
		{"unsupported aspect", func(event *generated.EnrichedEvent, _ *ports.CredentialOwner) { event.Event.AspectType = 0 }},
		{"athlete event", func(event *generated.EnrichedEvent, _ *ports.CredentialOwner) {
			event.Event.ObjectType = generated.ObjectType_OBJECT_TYPE_ATHLETE
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			event, owner := activityForPublishTest()
			test.mutate(event, &owner)
			if err := p.Publish(context.Background(), event, owner, "test"); err == nil {
				t.Fatal("accepted an unbound activity event")
			}
		})
	}
	if len(server.Messages()) != 0 {
		t.Fatal("rejected activity event reached Pub/Sub")
	}
}
