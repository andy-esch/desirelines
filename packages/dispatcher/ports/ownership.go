package ports

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
)

// CredentialOwner pins a grant to its app UID, Strava subject and generation.
type CredentialOwner struct {
	UID        string
	Subject    int64
	Generation string
}

// Validate checks the UID, Strava subject and presence of a generation.
func (o CredentialOwner) Validate() error {
	if err := activityconnection.ValidateUID(o.UID); err != nil {
		return fmt.Errorf("%w: invalid credential UID", activityconnection.ErrConflict)
	}
	if o.Subject <= 0 {
		return fmt.Errorf("%w: invalid Strava subject", activityconnection.ErrConflict)
	}
	if o.Generation == "" {
		return fmt.Errorf("%w: missing connection generation", activityconnection.ErrConflict)
	}
	return nil
}

// ConnectionResolver reads the authoritative active ownership pair; never cache it.
type ConnectionResolver interface {
	ResolveConnection(context.Context, string) (activityconnection.ResolvedConnection, error)
}

// ResolveOwner refuses missing, inactive or inconsistent registry records.
func ResolveOwner(ctx context.Context, resolver ConnectionResolver, subject int64) (CredentialOwner, error) {
	if resolver == nil {
		return CredentialOwner{}, errors.New("activity connection resolver is required")
	}
	subjectKey := strconv.FormatInt(subject, 10)
	connection, err := resolver.ResolveConnection(ctx, subjectKey)
	if err != nil {
		return CredentialOwner{}, fmt.Errorf("resolve activity owner: %w", err)
	}
	if connection.Validate() != nil || connection.Subject != subjectKey ||
		connection.Status != activityconnection.Active || connection.Generation == "" {
		return CredentialOwner{}, activityconnection.ErrConflict
	}
	return CredentialOwner{UID: connection.UID, Subject: subject, Generation: connection.Generation}, nil
}
