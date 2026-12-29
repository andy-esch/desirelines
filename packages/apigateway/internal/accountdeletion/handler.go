// Package accountdeletion lets a signed-in person delete their own account.
//
// The gateway ends access and asks the deletion service to remove the data. It
// covers accounts without a connected provider. A connected account is deleted by
// disconnecting at the provider, which also revokes the grant.
package accountdeletion

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/server"
	"github.com/andy-esch/desirelines/packages/apigateway/middleware"
	"github.com/andy-esch/desirelines/packages/shared/apierrors"
)

const (
	markTimeout    = 10 * time.Second
	publishTimeout = 10 * time.Second
	maxBodyBytes   = 1024
	emailProvider  = "password" // Firebase's provider ID for email links too.
	// RecentSignIn is how long after signing in an account can be deleted. Refreshing
	// a token doesn't extend it.
	RecentSignIn = 5 * time.Minute
	maxClockSkew = time.Minute
)

var (
	// ErrNotFound means the login has no account.
	ErrNotFound = errors.New("no account for this login")
	// ErrConnected means a provider connection must be removed first.
	ErrConnected = errors.New("account has a provider connection")
	// ErrConflict means the login doesn't match the account, or its state is unknown.
	ErrConflict = errors.New("account needs review")
)

// Store ends access and marks the account for deletion in one step. It succeeds
// again for an account that is already marked, so a lost request can be repeated.
type Store interface {
	MarkDeleting(ctx context.Context, session auth.Session) error
}

// Publisher asks the deletion service to remove a marked account. It returns nil
// only after the request is stored durably.
type Publisher interface {
	PublishAccountDeletion(ctx context.Context, uid string) error
}

// Handler serves account deletion requests.
type Handler struct {
	store     Store
	publisher Publisher
	logger    *slog.Logger
	now       func() time.Time
}

// NewHandler requires every dependency, so a missing one fails at startup.
func NewHandler(store Store, publisher Publisher, logger *slog.Logger) (*Handler, error) {
	if store == nil || publisher == nil || logger == nil {
		return nil, errors.New("account deletion handler: store, publisher and logger are required")
	}
	return &Handler{store: store, publisher: publisher, logger: logger, now: time.Now}, nil
}

type deletionRequest struct {
	ConfirmUID string `json:"confirm_uid"`
}

type deletionResponse struct {
	Status string `json:"status"`
}

// HandleDeletion handles POST /v1/identity/deletion. The verified token decides
// which account is deleted. The body only confirms it.
func (h *Handler) HandleDeletion(w http.ResponseWriter, r *http.Request) {
	session, ok := middleware.GetSession(r.Context())
	if !ok {
		apierrors.WriteError(w, r, apierrors.ErrUnauthorized, h.logger)
		return
	}
	if session.Provider != emailProvider || !session.EmailVerified || session.Email == "" {
		apierrors.WriteCoded(w, r, h.logger, http.StatusForbidden, "EMAIL_SIGN_IN_REQUIRED",
			"Sign in with a verified email link.", "deletion requires a verified email session")
		return
	}
	if age := h.now().Sub(middleware.GetSignInTime(r.Context())); age > RecentSignIn || age < -maxClockSkew {
		apierrors.WriteCoded(w, r, h.logger, http.StatusForbidden, "RECENT_SIGN_IN_REQUIRED",
			"Sign in again to delete your account.", "sign-in is not recent")
		return
	}
	var body deletionRequest
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&body)
	if err != nil || body.ConfirmUID != session.UID {
		apierrors.WriteCoded(w, r, h.logger, http.StatusBadRequest, "CONFIRMATION_REQUIRED",
			"Confirm which account to delete.", "confirm_uid must match the signed-in account")
		return
	}

	// Finish even if the person closes the page. Stopping between the two steps would
	// end their access and leave their data.
	ctx := context.WithoutCancel(r.Context())
	if err = h.mark(ctx, session); err != nil {
		h.deny(w, r, session, err)
		return
	}
	if err = h.publish(ctx, session.UID); err != nil {
		h.incomplete(w, r, session, err)
		return
	}
	h.logger.Info("Account deletion requested", "uid", session.UID)
	server.RespondJSON(w, http.StatusAccepted, deletionResponse{Status: "deleting"}, h.logger)
}

func (h *Handler) mark(ctx context.Context, session auth.Session) error {
	ctx, cancel := context.WithTimeout(ctx, markTimeout)
	defer cancel()
	return h.store.MarkDeleting(ctx, session) //nolint:wrapcheck // Stable sentinels for deny.
}

func (h *Handler) publish(ctx context.Context, uid string) error {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	return h.publisher.PublishAccountDeletion(ctx, uid) //nolint:wrapcheck // Logged by the caller.
}

func (h *Handler) deny(w http.ResponseWriter, r *http.Request, session auth.Session, err error) {
	for _, denial := range []struct {
		err           error
		status        int
		code, message string
	}{
		{ErrNotFound, http.StatusNotFound, "ACCOUNT_NOT_FOUND", "This login has no account."},
		{ErrConnected, http.StatusConflict, "PROVIDER_CONNECTED", "Disconnect your connected services first."},
		{ErrConflict, http.StatusConflict, "ACCOUNT_CONFLICT", "This account needs a review before it can be deleted."},
	} {
		if errors.Is(err, denial.err) {
			h.logger.Warn("Account deletion denied", "code", denial.code, "uid", session.UID)
			apierrors.WriteCoded(w, r, h.logger, denial.status, denial.code, denial.message, "account deletion denied")
			return
		}
	}
	h.incomplete(w, r, session, err)
}

// incomplete covers both a failed publish and a failed mark, whose write may still
// have landed. Either can leave an account without access and with its data. An alert
// matches the account_deletion field.
func (h *Handler) incomplete(w http.ResponseWriter, r *http.Request, session auth.Session, err error) {
	h.logger.Error("Account deletion did not finish", "account_deletion", "incomplete", "error", err, "uid", session.UID)
	apierrors.WriteCoded(w, r, h.logger, http.StatusServiceUnavailable, "DELETION_UNAVAILABLE",
		"Account deletion didn't finish. Try again.", "account deletion failed")
}
