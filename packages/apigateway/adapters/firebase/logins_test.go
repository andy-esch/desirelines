package firebase

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
)

func lookup(t *testing.T, status int, body string) (*invitation.Login, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ LocalID []string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !reflect.DeepEqual(request.LocalID, []string{"uid"}) {
			t.Errorf("request = %+v, %v", request, err)
		}
		if r.Method != http.MethodPost || r.URL.Path != "/identitytoolkit.googleapis.com/v1/projects/project/accounts:lookup" ||
			r.Header.Get("Authorization") != "Bearer owner" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(status)
		if _, err := w.Write([]byte(body)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	reader, err := NewLoginReader(t.Context(), "project", strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	return reader.Login(t.Context(), "uid")
}

const linkLogin = `"localId":"uid","email":"New@example.com","emailVerified":true,"createdAt":"1800000000123",` +
	`"emailLinkSignin":true,"providerUserInfo":[{"providerId":"password"}]`

func TestLoginReportsAPassword(t *testing.T) {
	for name, tc := range map[string]struct {
		fields string
		want   bool
	}{
		"link only":                    {"", false},
		"password since removed":       {`,"passwordUpdatedAt":1800000000456`, true},
		"password":                     {`,"passwordHash":"aGFzaA==","passwordUpdatedAt":1800000000456`, true},
		"password without hash access": {`,"passwordHash":"UkVEQUNURUQ="`, true},
		"date sent as text":            {`,"passwordUpdatedAt":"1800000000456"`, true},
	} {
		login, err := lookup(t, http.StatusOK, `{"users":[{`+linkLogin+tc.fields+`}]}`)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := &invitation.Login{
			Email: "New@example.com", EmailVerified: true, CreatedAt: time.UnixMilli(1_800_000_000_123),
			Providers: []string{"password"}, UsedEmailLink: true, EverHadPassword: tc.want,
		}
		if !reflect.DeepEqual(login, want) {
			t.Errorf("%s: login = %+v", name, login)
		}
	}
}

func TestLoginFailsWithoutACompleteAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"no permission": {http.StatusForbidden, `{"error":{"message":"New@example.com"}}`},
		"no login":      {http.StatusOK, `{}`},
		"other login":   {http.StatusOK, `{"users":[{"localId":"other","email":"New@example.com","createdAt":"1"}]}`},
		"no creation":   {http.StatusOK, `{"users":[{"localId":"uid","email":"New@example.com"}]}`},
		"two logins":    {http.StatusOK, `{"users":[{` + linkLogin + `},{` + linkLogin + `}]}`},
		"not JSON":      {http.StatusOK, `New@example.com`},
	} {
		login, err := lookup(t, tc.status, tc.body)
		if err == nil || login != nil {
			t.Errorf("%s: accepted %+v", name, login)
		} else if strings.Contains(err.Error(), "example.com") {
			t.Errorf("%s: error holds the address: %v", name, err)
		}
	}
}

func TestNewLoginReaderRequiresAProject(t *testing.T) {
	if _, err := NewLoginReader(t.Context(), "", "localhost:1"); err == nil {
		t.Error("accepted no project")
	}
}
