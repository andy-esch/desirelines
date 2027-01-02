package signinlink

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	testEmail = "person@example.com"
	testLink  = "https://app.example.com/auth/email?apiKey=key&mode=signIn&oobCode=secret-code"
)

type fake struct {
	reserveErr, releaseErr, linkErr, sendErr error
	calls                                    []string
	to                                       string
	message                                  *Message
}

func (f *fake) Reserve(_ context.Context, email string) error {
	f.calls = append(f.calls, "reserve "+email)
	return f.reserveErr
}

func (f *fake) Release(ctx context.Context, _ string) error {
	f.calls = append(f.calls, "release")
	return errors.Join(f.releaseErr, ctx.Err())
}

func (f *fake) SignInLink(context.Context, string) (string, error) {
	f.calls = append(f.calls, "link")
	return testLink, f.linkErr
}

func (f *fake) Send(_ context.Context, to string, message *Message) error {
	f.calls = append(f.calls, "send")
	f.to, f.message = to, message
	return f.sendErr
}

func request(t *testing.T, f *fake, body string, wait time.Duration) (response *httptest.ResponseRecorder, logs string) {
	t.Helper()
	var out bytes.Buffer
	handler, err := NewHandler(f, f, f, slog.New(slog.NewJSONHandler(&out, nil)))
	if err != nil {
		t.Fatal(err)
	}
	handler.minDuration = wait
	response = httptest.NewRecorder()
	handler.HandleSignInLink(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body)))
	return response, out.String()
}

func TestEveryoneGetsTheSameAnswer(t *testing.T) {
	const wait = 50 * time.Millisecond
	var first string
	for _, tc := range []struct {
		name  string
		err   error
		calls string
		log   string
	}{
		{"has access", nil, "reserve person@example.com,link,send", `"sign_in_email":"sent"`},
		{"no access", ErrNoAccess, "reserve person@example.com", `"reason":"address has no access"`},
		{"asked again", ErrRecentlySent, "reserve person@example.com", `"reason":"a link was just sent"`},
		{"address limit", ErrAddressLimit, "reserve person@example.com", `"level":"WARN"`},
		{"daily limit", ErrDailyLimit, "reserve person@example.com", `"sign_in_email":"failed","stage":"check"`},
	} {
		f := &fake{reserveErr: tc.err}
		start := time.Now()
		w, logs := request(t, f, `{"email":" Person@Example.com "}`, wait)
		if took := time.Since(start); took < wait {
			t.Errorf("%s: answered in %v, which shows that nothing was sent", tc.name, took)
		}
		if first == "" {
			first = w.Body.String()
		}
		if w.Code != http.StatusAccepted || w.Body.String() != first {
			t.Errorf("%s: %d %s", tc.name, w.Code, w.Body)
		}
		if got := strings.Join(f.calls, ","); got != tc.calls {
			t.Errorf("%s: calls = %s", tc.name, got)
		}
		if !strings.Contains(logs, tc.log) {
			t.Errorf("%s: logs = %s", tc.name, logs)
		}
		assertPrivate(t, logs)
	}
}

func TestFailuresAlertAndAllowARetry(t *testing.T) {
	broken := errors.New("broken")
	for _, tc := range []struct {
		stage string
		fake  fake
		calls string
	}{
		{"check", fake{reserveErr: broken}, "reserve person@example.com"},
		{"link", fake{linkErr: broken}, "reserve person@example.com,link,release"},
		{"send", fake{sendErr: broken}, "reserve person@example.com,link,send,release"},
		{"send", fake{sendErr: broken, releaseErr: broken}, "reserve person@example.com,link,send,release"},
	} {
		w, logs := request(t, &tc.fake, `{"email":"person@example.com"}`, 0)
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "SIGN_IN_EMAIL_UNAVAILABLE") {
			t.Errorf("%s: %d %s", tc.stage, w.Code, w.Body)
		}
		if got := strings.Join(tc.fake.calls, ","); got != tc.calls {
			t.Errorf("%s: calls = %s", tc.stage, got)
		}
		// The alert matches this field.
		if !strings.Contains(logs, `"sign_in_email":"failed","stage":"`+tc.stage+`"`) {
			t.Errorf("%s: logs = %s", tc.stage, logs)
		}
		assertPrivate(t, logs)
	}
}

func TestADisabledLoginIsDeclined(t *testing.T) {
	f := &fake{linkErr: fmt.Errorf("login is disabled: %w", ErrNoAccess)}
	w, logs := request(t, f, `{"email":"person@example.com"}`, 0)
	if w.Code != http.StatusAccepted || !strings.Contains(logs, `"sign_in_email":"declined"`) || strings.Contains(logs, "failed") {
		t.Errorf("%d, logs = %s", w.Code, logs)
	}
	if got := strings.Join(f.calls, ","); got != "reserve person@example.com,link,release" {
		t.Errorf("calls = %s", got)
	}
}

func assertPrivate(t *testing.T, logs string) {
	t.Helper()
	for _, private := range []string{"person", "Person", "example.com", "secret-code"} {
		if strings.Contains(logs, private) {
			t.Errorf("logs contain %q: %s", private, logs)
		}
	}
}

func TestRejectsARequestWithoutOneAddress(t *testing.T) {
	for _, body := range []string{
		"", "{", `{}`, `{"email":"nobody"}`, `{"email":"a@example.com, b@example.com"}`,
		`{"email":"Name <a@example.com>"}`, `{"email":"a@example.com\r\nBcc: b@example.com"}`,
		`{"email":"` + strings.Repeat("a", maxBodyBytes) + `@example.com"}`,
	} {
		f := &fake{}
		w, logs := request(t, f, body, 0)
		if w.Code != http.StatusBadRequest || len(f.calls) != 0 {
			t.Errorf("%.60s: %d after %v", body, w.Code, f.calls)
		}
		assertPrivate(t, logs)
	}
}

func TestClosingThePageStillSends(t *testing.T) {
	f := &fake{}
	handler, err := NewHandler(f, f, f, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	handler.HandleSignInLink(httptest.NewRecorder(),
		httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(`{"email":"person@example.com"}`)))
	if f.message == nil || time.Since(start) >= minDuration {
		t.Errorf("sent = %v after %v", f.message != nil, time.Since(start))
	}
}

func TestMessage(t *testing.T) {
	message, err := newMessage(testLink, time.Date(2027, 1, 2, 15, 4, 5, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	escaped := strings.ReplaceAll(testLink, "&", "&amp;")
	if !strings.Contains(message.Text, "\n"+testLink+"\n") || strings.Count(message.HTML, `href="`+escaped+`"`) != 1 {
		t.Error("each body needs exactly one working link")
	}
	for name, body := range map[string]string{"text": message.Text, "html": message.HTML} {
		for _, want := range []string{"Desirelines", "Jan 2 at 15:04:05 UTC", "only the newest works", "ignore this email"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s body lacks %q", name, want)
			}
		}
	}
	// Remote content would tell a server when the email is opened.
	for _, remote := range []string{"<img", "src=", "url(", "<link"} {
		if strings.Contains(message.HTML, remote) {
			t.Errorf("HTML loads remote content: %s", remote)
		}
	}
}

func TestNewHandler(t *testing.T) {
	f, logger := &fake{}, slog.New(slog.DiscardHandler)
	// A "no" that's faster than sending would show who has access.
	if handler, err := NewHandler(f, f, f, logger); err != nil || handler.minDuration < 2*time.Second {
		t.Errorf("handler = %+v, %v", handler, err)
	}
	for _, build := range []func() (*Handler, error){
		func() (*Handler, error) { return NewHandler(nil, f, f, logger) },
		func() (*Handler, error) { return NewHandler(f, nil, f, logger) },
		func() (*Handler, error) { return NewHandler(f, f, nil, logger) },
		func() (*Handler, error) { return NewHandler(f, f, f, nil) },
	} {
		if _, err := build(); err == nil {
			t.Error("a missing dependency was accepted")
		}
	}
}
