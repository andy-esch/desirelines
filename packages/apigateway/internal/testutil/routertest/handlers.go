// Package routertest builds gateway handlers for tests that exercise the router.
package routertest

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/andy-esch/desirelines/packages/apigateway/config"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/activities"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/health"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/server"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/sports"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/synthetic"
	"github.com/andy-esch/desirelines/packages/apigateway/repository"
)

// NewHandlers wires the real activity, health, sports and fault handlers.
// The OAuth and identity stubs let tests exercise routing without Firebase or Strava.
func NewHandlers(repo repository.ActivityRepository, logger *slog.Logger) *server.Handlers {
	sportConfig, err := config.NewSportConfig("")
	if err != nil {
		//nolint:forbidigo // A broken embedded config prevents every router test from running.
		panic(fmt.Sprintf("failed to load sport config for tests: %v", err))
	}

	// Skip retry delays in failure-path tests. The health package tests backoff.
	return &server.Handlers{
		Health:          health.NewHandlerWithOptions(repo, logger, health.DefaultHealthCheckTimeout, 0),
		Sports:          sports.NewHandler(logger, sportConfig),
		Auth:            oauthHandler{},
		Activities:      activities.NewHandler(repo, sportConfig, logger),
		Admission:       IdentityHandler(ok),
		AccountDeletion: IdentityHandler(ok),
		SignInLink:      IdentityHandler(ok),
		SyntheticFault:  synthetic.NewHandler(logger),
	}
}

func ok(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

type oauthHandler struct{}

func (oauthHandler) HandleInitiate(w http.ResponseWriter, r *http.Request) {
	ok(w, r)
}

func (oauthHandler) HandleInitiateStart(w http.ResponseWriter, r *http.Request) {
	ok(w, r)
}

func (oauthHandler) HandleCallback(w http.ResponseWriter, r *http.Request) {
	ok(w, r)
}

// IdentityHandler lets tests of the identity routes observe calls independently.
type IdentityHandler http.HandlerFunc

// HandleAdmission invokes the configured admission stub.
func (h IdentityHandler) HandleAdmission(w http.ResponseWriter, r *http.Request) {
	h(w, r)
}

// HandleSignInLink invokes the configured sign-in link stub.
func (h IdentityHandler) HandleSignInLink(w http.ResponseWriter, r *http.Request) {
	h(w, r)
}

// HandleDeletion invokes the configured deletion stub.
func (h IdentityHandler) HandleDeletion(w http.ResponseWriter, r *http.Request) {
	h(w, r)
}
