package invitation

import (
	"context"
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
	admissionTimeout = 10 * time.Second
	emailProvider    = "password" // Firebase's provider ID for email links too.
)

// Admitter returns nil once the session has access, claiming an invitation if
// that is what grants it.
type Admitter interface {
	Admit(ctx context.Context, claimant *Claimant) error
}

// Login is the current state of a Firebase login.
type Login struct {
	Email         string
	EmailVerified bool
	Disabled      bool
	CreatedAt     time.Time
	Providers     []string
	UsedEmailLink bool
	// EverHadPassword stays true after the password is removed.
	EverHadPassword bool
}

// LoginReader returns an error unless it can read the whole login.
type LoginReader interface {
	Login(ctx context.Context, uid string) (*Login, error)
}

// Handler serves the admission check that follows email sign-in.
type Handler struct {
	admitter Admitter
	logins   LoginReader
	logger   *slog.Logger
}

// NewHandler requires every dependency, so a missing one fails at startup.
func NewHandler(admitter Admitter, logins LoginReader, logger *slog.Logger) (*Handler, error) {
	if admitter == nil || logins == nil || logger == nil {
		return nil, errors.New("admission handler: admitter, login reader and logger are required")
	}
	return &Handler{admitter: admitter, logins: logins, logger: logger}, nil
}

type admissionResponse struct {
	Status string `json:"status"`
}

// HandleAdmission handles POST /v1/identity/admission. It reads identity only
// from the verified token and ignores any request body.
func (h *Handler) HandleAdmission(w http.ResponseWriter, r *http.Request) {
	session, ok := middleware.GetSession(r.Context())
	if !ok {
		apierrors.WriteError(w, r, apierrors.ErrUnauthorized, h.logger)
		return
	}
	if session.Provider != emailProvider || !session.EmailVerified || session.Email == "" {
		apierrors.WriteCoded(w, r, h.logger, http.StatusForbidden, "EMAIL_SIGN_IN_REQUIRED",
			"Sign in with a verified email link.", "admission requires a verified email session")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), admissionTimeout)
	defer cancel()
	// Read the login here: the claim runs in a transaction that may retry.
	login, err := h.logins.Login(ctx, session.UID)
	if err != nil {
		h.unavailable(w, r, session, err)
		return
	}
	err = h.admitter.Admit(ctx, newClaimant(session, login))
	if err == nil {
		server.RespondJSON(w, http.StatusOK, admissionResponse{Status: "admitted"}, h.logger)
		return
	}
	h.deny(w, r, session, err)
}

func newClaimant(session auth.Session, login *Login) *Claimant {
	claimant := &Claimant{Session: session}
	if login == nil {
		return claimant
	}
	claimant.LoginCreatedAt = login.CreatedAt
	claimant.LinkOnly = !login.Disabled && login.EmailVerified && login.Email == session.Email &&
		login.UsedEmailLink && !login.EverHadPassword
	for _, provider := range login.Providers {
		if provider != emailProvider {
			claimant.LinkOnly = false
		}
	}
	return claimant
}

func (h *Handler) deny(w http.ResponseWriter, r *http.Request, session auth.Session, err error) {
	for _, denial := range []struct {
		err           error
		status        int
		code, message string
	}{
		{ErrNotInvited, http.StatusForbidden, "NOT_INVITED", "This email address hasn't been invited."},
		{ErrExpired, http.StatusForbidden, "INVITATION_EXPIRED", "This invitation has expired."},
		{ErrRevoked, http.StatusForbidden, "INVITATION_REVOKED", "This invitation is no longer valid."},
		{ErrConflict, http.StatusConflict, "ADMISSION_CONFLICT", "This account needs a review before it can be used."},
	} {
		if errors.Is(err, denial.err) {
			h.logger.Warn("Admission denied", "code", denial.code, "uid", session.UID)
			apierrors.WriteCoded(w, r, h.logger, denial.status, denial.code, denial.message, "admission denied")
			return
		}
	}
	h.unavailable(w, r, session, err)
}

func (h *Handler) unavailable(w http.ResponseWriter, r *http.Request, session auth.Session, err error) {
	h.logger.Error("Admission check failed", "error", err, "uid", session.UID)
	apierrors.WriteCoded(w, r, h.logger, http.StatusServiceUnavailable, "AUTHORIZATION_UNAVAILABLE",
		"Authorization temporarily unavailable", "admission check failed")
}
