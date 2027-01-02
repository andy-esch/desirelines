package firebase

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/signinlink"
)

const page = "https://app.example.com/auth/email"

func makeLink(t *testing.T, status int, body string) (string, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		// Without returnOobLink Google would send its own email.
		if request["returnOobLink"] != true || request["requestType"] != "EMAIL_SIGNIN" || request["canHandleCodeInApp"] != true ||
			request["continueUrl"] != page || request["email"] != "person@example.com" {
			t.Errorf("request = %v", request)
		}
		if !strings.HasSuffix(r.URL.Path, "/v1/projects/project/accounts:sendOobCode") {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.WriteHeader(status)
		if _, err := w.Write([]byte(body)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	links, err := NewLinkMaker(t.Context(), "project", strings.TrimPrefix(server.URL, "http://"), page)
	if err != nil {
		t.Fatal(err)
	}
	return links.SignInLink(t.Context(), "person@example.com")
}

func TestSignInLinkOpensTheApp(t *testing.T) {
	link, err := makeLink(t, http.StatusOK, `{"oobLink":"https://project.firebaseapp.com/__/auth/action?apiKey=key&mode=signIn&oobCode=co%2Bde&continueUrl=https://app.example.com/auth/email&lang=en"}`)
	if err != nil || link != page+"?apiKey=key&mode=signIn&oobCode=co%2Bde" {
		t.Errorf("link = %s, %v", link, err)
	}
}

func TestADisabledLoginHasNoAccess(t *testing.T) {
	if _, err := makeLink(t, http.StatusBadRequest, `{"error":{"message":"USER_DISABLED"}}`); !errors.Is(err, signinlink.ErrNoAccess) {
		t.Errorf("err = %v", err)
	}
}

func TestSignInLinkErrorsStayPrivate(t *testing.T) {
	for name, tc := range map[string]struct {
		status     int
		body, want string
	}{
		"sign-ups closed": {http.StatusBadRequest, `{"error":{"message":"ADMIN_ONLY_OPERATION"}}`, "status 400 ADMIN_ONLY_OPERATION"},
		"with details":    {http.StatusBadRequest, `{"error":{"message":"INVALID_EMAIL : person@example.com is wrong"}}`, "status 400 INVALID_EMAIL"},
		"not JSON":        {http.StatusBadGateway, `person@example.com`, "status 502"},
		"unreadable":      {http.StatusOK, `person@example.com`, "unreadable response"},
		"no link":         {http.StatusOK, `{"email":"person@example.com"}`, "no apiKey"},
		"bad link":        {http.StatusOK, `{"oobLink":"https://x/%zz?email=person"}`, "unreadable link"},
		"another kind":    {http.StatusOK, `{"oobLink":"https://x/?apiKey=key&mode=resetPassword&oobCode=person"}`, "something else"},
		"no code":         {http.StatusOK, `{"oobLink":"https://x/?apiKey=key&mode=signIn"}`, "no oobCode"},
	} {
		link, err := makeLink(t, tc.status, tc.body)
		if err == nil || link != "" || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "person") {
			t.Errorf("%s: %q, %v", name, link, err)
		}
	}
}
