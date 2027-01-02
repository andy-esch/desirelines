package smtp

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http/httptest"
	"net/mail"
	"strings"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/signinlink"
)

// fakeKey is kept out of the settings so that the secret scanner ignores it.
const fakeKey = "not-real"

var message = &signinlink.Message{
	Subject: "Sign in",
	Text:    "Text with a long link https://app.example.com/?" + strings.Repeat("x=1&", 40) + "\n.\nafter a dot\n",
	HTML:    "<p>HTML é</p>",
}

// provider is a TLS mail server for one session. refuse maps a command to its reply.
func provider(t *testing.T, refuse map[string]string) (mailer *Mailer, session <-chan string) {
	t.Helper()
	certificates := httptest.NewTLSServer(nil)
	t.Cleanup(certificates.Close)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: certificates.TLS.Certificates, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := listener.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	received := make(chan string, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			received <- ""
			return
		}
		received <- serve(conn, refuse)
		conn.Close() //nolint:errcheck,gosec // The client may have closed it already.
	}()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	mailer, err = NewMailer(&Config{Address: "example.com:" + port, Username: "user", Password: fakeKey, From: "Desirelines <signin@mail.example.com>"})
	if err != nil {
		t.Fatal(err)
	}
	// The test certificate names example.com but listens locally.
	mailer.cfg.Address = listener.Addr().String()
	mailer.tls.RootCAs = x509.NewCertPool()
	mailer.tls.RootCAs.AddCert(certificates.Certificate())
	return mailer, received
}

func serve(conn net.Conn, refuse map[string]string) string {
	var seen strings.Builder
	reply := func(line string) {
		fmt.Fprintf(conn, "%s\r\n", line) //nolint:errcheck // The next read reports a closed connection.
	}
	reply("220 ready")
	lines := bufio.NewReader(conn)
	for inData := false; ; {
		line, err := lines.ReadString('\n')
		if err != nil {
			return seen.String()
		}
		if inData && strings.HasPrefix(line, "..") {
			line = line[1:] // SMTP doubles a dot that starts a line.
			seen.WriteString(line)
			continue
		}
		seen.WriteString(line)
		command, _, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		refusal, refused := refuse[command]
		switch {
		case inData:
			if line == ".\r\n" {
				inData = false
				if refusal = refuse["."]; refusal != "" {
					reply(refusal)
				} else {
					reply("250 accepted")
				}
			}
		case refused:
			reply(refusal)
		case command == "EHLO":
			reply("250-hello\r\n250 AUTH PLAIN")
		case command == "AUTH":
			reply("235 welcome")
		case command == "DATA":
			inData = true
			reply("354 go ahead")
		case command == "QUIT":
			reply("221 bye")
			return seen.String()
		default:
			reply("250 ok")
		}
	}
}

func TestSend(t *testing.T) {
	mailer, session := provider(t, nil)
	if err := mailer.Send(t.Context(), "person@example.com", message); err != nil {
		t.Fatal(err)
	}
	seen := <-session
	if !strings.Contains(seen, "MAIL FROM:<signin@mail.example.com>") || !strings.Contains(seen, "RCPT TO:<person@example.com>") {
		t.Errorf("session = %s", seen)
	}
	_, data, _ := strings.Cut(seen, "DATA\r\n")
	for line := range strings.SplitSeq(data, "\r\n") {
		if len(line) > 998 {
			t.Error("a line is too long for SMTP")
		}
	}
	parsed, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"From": `"Desirelines" <signin@mail.example.com>`, "To": "<person@example.com>", "Subject": "Sign in",
	} {
		if got := parsed.Header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if !strings.HasSuffix(parsed.Header.Get("Message-ID"), "@mail.example.com>") {
		t.Errorf("Message-ID = %q", parsed.Header.Get("Message-ID"))
	}
	if date, dateErr := parsed.Header.Date(); dateErr != nil || time.Since(date) > time.Minute {
		t.Errorf("Date = %v, %v", date, dateErr)
	}
	checkBodies(t, parsed)
}

func checkBodies(t *testing.T, parsed *mail.Message) {
	t.Helper()
	_, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	parts := multipart.NewReader(parsed.Body, params["boundary"])
	for _, want := range []string{message.Text, message.HTML} {
		part, partErr := parts.NextRawPart()
		if partErr != nil {
			t.Fatal(partErr)
		}
		body, readErr := io.ReadAll(quotedprintable.NewReader(part))
		if readErr != nil || strings.ReplaceAll(string(body), "\r\n", "\n") != want {
			t.Errorf("part = %q, %v", body, readErr)
		}
	}
}

func TestRefusalsKeepOnlyTheStatus(t *testing.T) {
	for command, want := range map[string]string{
		"AUTH": "sign in: status 535", "MAIL": "sender: status 535", "RCPT": "recipient: status 535",
		"DATA": "message: status 535", ".": "message: status 535",
	} {
		mailer, session := provider(t, map[string]string{command: "535 person@example.com " + fakeKey})
		err := mailer.Send(t.Context(), "person@example.com", message)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "person") || strings.Contains(err.Error(), fakeKey) {
			t.Errorf("%s: %v", command, err)
		}
		<-session
	}
}

func TestUnreadableRepliesStayPrivate(t *testing.T) {
	for _, reply := range []string{"ERR bad person@example.com", "no"} {
		mailer, session := provider(t, map[string]string{"RCPT": reply})
		err := mailer.Send(t.Context(), "person@example.com", message)
		if err == nil || err.Error() != "mail provider recipient: unreadable reply" {
			t.Errorf("%q: %v", reply, err)
		}
		<-session
	}
}

func TestSendTakesOnePlainAddress(t *testing.T) {
	mailer, _ := provider(t, nil)
	for _, to := range []string{"", "a@example.com>, <b@example.com", "A <a@example.com>", "a@example.com, b@example.com"} {
		if err := mailer.Send(t.Context(), to, message); err == nil || err.Error() != "mailer: invalid recipient" {
			t.Errorf("%q: %v", to, err)
		}
	}
}

func TestSendGivesUpAtTheDeadline(t *testing.T) {
	// Accepts the connection, then says nothing.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close() //nolint:errcheck // Test listener.
	mailer, err := NewMailer(&Config{Address: listener.Addr().String(), Username: "user", Password: fakeKey, From: "a@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err = mailer.Send(ctx, "person@example.com", message); err == nil {
		t.Error("a silent provider counted as sent")
	}
}

func TestSendRefusesAnUntrustedCertificate(t *testing.T) {
	mailer, _ := provider(t, nil)
	mailer.tls.RootCAs = x509.NewCertPool()
	if err := mailer.Send(t.Context(), "person@example.com", message); err == nil {
		t.Error("the key went to a server that couldn't prove its name")
	}
}

func TestNewMailerRejectsIncompleteSettings(t *testing.T) {
	good := Config{Address: "smtp.example.com:465", Username: "user", Password: fakeKey, From: "a@example.com"}
	if mailer, err := NewMailer(&good); err != nil || mailer.tls.MinVersion != tls.VersionTLS12 {
		t.Errorf("good settings: %v, and older TLS must be refused", err)
	}
	for name, change := range map[string]func(*Config){
		"no port":     func(c *Config) { c.Address = "smtp.example.com" },
		"empty port":  func(c *Config) { c.Address = "smtp.example.com:" },
		"no sender":   func(c *Config) { c.From = "" },
		"no username": func(c *Config) { c.Username = "" },
		"no password": func(c *Config) { c.Password = "" },
	} {
		cfg := good
		change(&cfg)
		if _, err := NewMailer(&cfg); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
