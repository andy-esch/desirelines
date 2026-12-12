package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"time"

	"github.com/andy-esch/desirelines/packages/dispatcher/adapters/bqrow"
	"github.com/andy-esch/desirelines/packages/dispatcher/adapters/pubsub"
	"github.com/andy-esch/desirelines/packages/dispatcher/ports"
)

type rowInput struct {
	Owner  ports.CredentialOwner
	ID     int64
	Second int64
	Delete bool
	Raw    json.RawMessage
}

var scratchTopic = regexp.MustCompile(`^scratch-shadow-[0-9a-f]{12}$`)

const guardedTopic = "desirelines-activity-rows-guarded-dev"

func run() error {
	if len(os.Args) != 2 || (os.Args[1] != guardedTopic && !scratchTopic.MatchString(os.Args[1])) {
		return fmt.Errorf("expected a guarded or scratch dev topic")
	}
	var input rowInput
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	publisher, err := pubsub.NewPublisher(ctx, "desirelines-dev", os.Args[1],
		slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	if err != nil {
		return err
	}
	defer publisher.Close(ctx)
	change := bqrow.ChangeTypeUpsert
	if input.Delete {
		change = bqrow.ChangeTypeDelete
	}
	seq := bqrow.SequenceNumber(input.Second, change, time.Unix(0, 1))
	var body []byte
	if input.Delete {
		body, err = bqrow.BuildDelete(bqrow.EncodingProto, input.ID, seq)
	} else {
		body, err = bqrow.BuildUpsert(bqrow.EncodingProto, input.Raw, seq)
	}
	if err != nil {
		return err
	}
	return publisher.PublishActivityRow(ctx, body, input.Owner, "analytics-shadow-rehearsal")
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
