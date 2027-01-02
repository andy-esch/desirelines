// Package signinlink emails a sign-in link to people who already have access or an
// open invitation. Everyone else gets the same answer and no email.
package signinlink

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/server"
	"github.com/andy-esch/desirelines/packages/shared/apierrors"
)

const (
	maxBodyBytes = 1024
	// sendTimeout stays below the server's 30-second write timeout.
	sendTimeout = 15 * time.Second
	// minDuration hides whether an email was sent, as long as sending is faster.
	minDuration = 2 * time.Second
)

// Limits on emails, not requests. A new link cancels earlier ones, so Cooldown also
// stops repeated requests from breaking a link that's on its way.
const (
	Cooldown        = time.Minute
	MaxPerAddress   = 10
	MaxPerDay       = 40 // Dev and prod share the provider's 100 a day.
	releaseTimeout  = 5 * time.Second
	responseMessage = "accepted"
)

// Reasons not to send. Any other error means the check itself failed.
var (
	ErrNoAccess     = errors.New("address has no access")
	ErrRecentlySent = errors.New("a link was just sent")
	ErrAddressLimit = errors.New("daily limit for this address")
	ErrDailyLimit   = errors.New("daily limit for all addresses")
)

// Store decides who gets an email. Addresses are normalized.
type Store interface {
	// Reserve counts one email and returns nil if it may be sent.
	Reserve(ctx context.Context, email string) error
	// Release gives back a reservation whose email wasn't sent, so the person can retry.
	Release(ctx context.Context, email string) error
}

// LinkMaker makes a one-time sign-in link, which cancels the address's earlier links.
// It returns ErrNoAccess if the login is disabled.
type LinkMaker interface {
	SignInLink(ctx context.Context, email string) (string, error)
}

// Mailer sends one message. Errors must not include the address or the message.
type Mailer interface {
	Send(ctx context.Context, to string, message *Message) error
}

// Handler serves requests for a sign-in link.
type Handler struct {
	store       Store
	links       LinkMaker
	mailer      Mailer
	logger      *slog.Logger
	now         func() time.Time
	minDuration time.Duration
}

// NewHandler requires every dependency, so a missing one fails at startup.
func NewHandler(store Store, links LinkMaker, mailer Mailer, logger *slog.Logger) (*Handler, error) {
	if store == nil || links == nil || mailer == nil || logger == nil {
		return nil, errors.New("sign-in link handler: store, link maker, mailer and logger are required")
	}
	return &Handler{store: store, links: links, mailer: mailer, logger: logger, now: time.Now, minDuration: minDuration}, nil
}

type linkRequest struct {
	Email string `json:"email"`
}

type linkResponse struct {
	Status string `json:"status"`
}

// HandleSignInLink handles POST /v1/identity/sign-in-link. Never log the address or link.
func (h *Handler) HandleSignInLink(w http.ResponseWriter, r *http.Request) {
	var body linkRequest
	decodeErr := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&body)
	email, emailErr := invitation.NormalizeEmail(body.Email)
	if decodeErr != nil || emailErr != nil {
		apierrors.WriteCoded(w, r, h.logger, http.StatusBadRequest, "INVALID_EMAIL",
			"Enter a valid email address.", "sign-in link request has no valid address")
		return
	}

	// Cloud Run stops the CPU after the response, so the email has to go out first.
	// Finish even if the person closes the page.
	earliest := time.NewTimer(h.minDuration)
	defer earliest.Stop()
	err := h.send(context.WithoutCancel(r.Context()), email)
	select {
	case <-earliest.C:
	case <-r.Context().Done():
	}
	if err != nil {
		apierrors.WriteCoded(w, r, h.logger, http.StatusServiceUnavailable, "SIGN_IN_EMAIL_UNAVAILABLE",
			"We couldn't send the email. Try again in a few minutes.", "sign-in email failed")
		return
	}
	server.RespondJSON(w, http.StatusAccepted, linkResponse{Status: responseMessage}, h.logger)
}

// send returns an error only when something is broken. Declining to send isn't one.
func (h *Handler) send(ctx context.Context, email string) error {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()

	switch err := h.store.Reserve(ctx, email); {
	case err == nil:
	case errors.Is(err, ErrNoAccess), errors.Is(err, ErrRecentlySent):
		h.logger.Info("Sign-in email not sent", "sign_in_email", "declined", "reason", err)
		return nil
	case errors.Is(err, ErrAddressLimit):
		h.logger.Warn("Sign-in email not sent", "sign_in_email", "declined", "reason", err)
		return nil
	case errors.Is(err, ErrDailyLimit):
		// Only people with access reach this limit, so a different answer would reveal them.
		_ = h.failed("check", err) //nolint:errcheck // It returns the same error, which only the alert needs.
		return nil
	default:
		return h.failed("check", err)
	}

	stage, err := h.deliver(ctx, email)
	if err == nil {
		h.logger.Info("Sign-in email sent", "sign_in_email", "sent")
		return nil
	}
	releaseCtx, releaseCancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer releaseCancel()
	if releaseErr := h.store.Release(releaseCtx, email); releaseErr != nil {
		h.logger.Warn("Sign-in email limit not given back", "error", releaseErr)
	}
	if errors.Is(err, ErrNoAccess) {
		h.logger.Info("Sign-in email not sent", "sign_in_email", "declined", "reason", err)
		return nil
	}
	return h.failed(stage, err)
}

func (h *Handler) deliver(ctx context.Context, email string) (stage string, err error) {
	link, err := h.links.SignInLink(ctx, email)
	if err != nil {
		return "link", err //nolint:wrapcheck // Logged with its stage.
	}
	message, err := newMessage(link, h.now())
	if err != nil {
		return "message", err
	}
	return "send", h.mailer.Send(ctx, email, message) //nolint:wrapcheck // Logged with its stage.
}

// failed logs the field that an alert matches.
func (h *Handler) failed(stage string, err error) error {
	h.logger.Error("Sign-in email failed", "sign_in_email", "failed", "stage", stage, "error", err)
	return err
}
