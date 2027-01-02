// Package smtp sends the gateway's email through a mail provider. Plain SMTP keeps the
// provider replaceable: changing it means changing settings.
package smtp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/signinlink"
)

// Config is the provider's account. Address is a host and port that expects TLS from
// the first byte, usually port 465.
type Config struct {
	Address, Username, Password string
	// From can include a name: "Desirelines <signin@example.com>".
	From string
}

// Mailer sends each message over its own connection.
type Mailer struct {
	cfg  Config
	host string
	from *mail.Address
	tls  *tls.Config
}

var _ signinlink.Mailer = (*Mailer)(nil)

// NewMailer checks the settings without connecting.
func NewMailer(cfg *Config) (*Mailer, error) {
	host, port, err := net.SplitHostPort(cfg.Address)
	if err != nil || host == "" {
		return nil, errors.New("mailer: address must be host:port")
	}
	if number, portErr := strconv.ParseUint(port, 10, 16); portErr != nil || number == 0 {
		return nil, errors.New("mailer: port must be a number")
	}
	from, err := mail.ParseAddress(cfg.From)
	if err != nil {
		return nil, errors.New("mailer: invalid sender")
	}
	if cfg.Username == "" || cfg.Password == "" {
		return nil, errors.New("mailer: username and password are required")
	}
	return &Mailer{cfg: *cfg, host: host, from: from, tls: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}, nil
}

// Send returns nil once the provider has accepted the message. It takes one plain address.
func (m *Mailer) Send(ctx context.Context, to string, message *signinlink.Message) error {
	if address, err := mail.ParseAddress(to); err != nil || address.Address != to {
		return errors.New("mailer: invalid recipient")
	}
	body, err := m.encode(to, message, time.Now())
	if err != nil {
		return err
	}
	conn, err := (&tls.Dialer{Config: m.tls}).DialContext(ctx, "tcp", m.cfg.Address)
	if err != nil {
		return fmt.Errorf("connect to mail provider: %w", err)
	}
	defer conn.Close() //nolint:errcheck // Quit already ends a successful session.
	if deadline, ok := ctx.Deadline(); ok {
		if err = conn.SetDeadline(deadline); err != nil {
			return fmt.Errorf("limit mail session: %w", err)
		}
	}
	client, err := smtp.NewClient(conn, m.host)
	if err != nil {
		return refused("greet", err)
	}
	if err = client.Auth(smtp.PlainAuth("", m.cfg.Username, m.cfg.Password, m.host)); err != nil {
		return refused("sign in", err)
	}
	if err = client.Mail(m.from.Address); err != nil {
		return refused("sender", err)
	}
	if err = client.Rcpt(to); err != nil {
		return refused("recipient", err)
	}
	data, err := client.Data()
	if err != nil {
		return refused("message", err)
	}
	if _, err = data.Write(body); err != nil {
		return refused("message", err)
	}
	// The provider accepts or refuses the message here.
	if err = data.Close(); err != nil {
		return refused("message", err)
	}
	// It's sent, so a failed goodbye doesn't matter.
	_ = client.Quit() //nolint:errcheck // See above.
	return nil
}

// refused keeps only the provider's status code. Its text can repeat the address.
func refused(step string, err error) error {
	var reply *textproto.Error
	if errors.As(err, &reply) {
		return fmt.Errorf("mail provider refused %s: status %d", step, reply.Code)
	}
	// This error quotes the whole reply.
	var malformed textproto.ProtocolError
	if errors.As(err, &malformed) {
		return fmt.Errorf("mail provider %s: unreadable reply", step)
	}
	return fmt.Errorf("mail provider %s: %w", step, err)
}

func (m *Mailer) encode(to string, message *signinlink.Message, at time.Time) ([]byte, error) {
	var out bytes.Buffer
	parts := multipart.NewWriter(&out)
	_, domain, _ := strings.Cut(m.from.Address, "@")
	for _, header := range [][2]string{
		{"From", m.from.String()},
		{"To", (&mail.Address{Address: to}).String()},
		{"Subject", mime.QEncoding.Encode("utf-8", message.Subject)},
		{"Date", at.Format(time.RFC1123Z)},
		{"Message-ID", "<" + rand.Text() + "@" + domain + ">"},
		{"Auto-Submitted", "auto-generated"},
		{"MIME-Version", "1.0"},
		{"Content-Type", "multipart/alternative; boundary=" + parts.Boundary()},
	} {
		out.WriteString(header[0] + ": " + header[1] + "\r\n")
	}
	out.WriteString("\r\n")
	// Mail apps show the last part they can display.
	for _, part := range [][2]string{{"text/plain", message.Text}, {"text/html", message.HTML}} {
		writer, err := parts.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {part[0] + "; charset=utf-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, fmt.Errorf("encode message: %w", err)
		}
		encoder := quotedprintable.NewWriter(writer)
		if _, err = encoder.Write([]byte(part[1])); err != nil {
			return nil, fmt.Errorf("encode message: %w", err)
		}
		if err = encoder.Close(); err != nil {
			return nil, fmt.Errorf("encode message: %w", err)
		}
	}
	if err := parts.Close(); err != nil {
		return nil, fmt.Errorf("encode message: %w", err)
	}
	return out.Bytes(), nil
}
