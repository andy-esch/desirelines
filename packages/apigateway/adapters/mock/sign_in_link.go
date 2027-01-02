package mock

import (
	"context"
	"log/slog"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/signinlink"
)

var (
	_ signinlink.Store  = SignInLinkStore{}
	_ signinlink.Mailer = (*Mailer)(nil)
)

// SignInLinkStore lets every address ask for a link, as often as it likes.
type SignInLinkStore struct{}

// Reserve always allows the email.
func (SignInLinkStore) Reserve(context.Context, string) error { return nil }

// Release does nothing.
func (SignInLinkStore) Release(context.Context, string) error { return nil }

// Mailer prints messages instead of sending them. Local development only: the text
// holds a working sign-in link.
type Mailer struct {
	logger *slog.Logger
}

// NewMailer creates a mailer that writes to the log.
func NewMailer(logger *slog.Logger) *Mailer {
	return &Mailer{logger: logger}
}

// Send logs the message's text.
func (m *Mailer) Send(_ context.Context, to string, message *signinlink.Message) error {
	m.logger.Info("Local email, not sent", "to", to, "subject", message.Subject, "text", message.Text)
	return nil
}
