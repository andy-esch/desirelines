// Package firebase reads Firebase logins and makes sign-in links for the API gateway.
package firebase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"google.golang.org/api/option"
	htransport "google.golang.org/api/transport/http"
)

const (
	identityToolkitURL = "https://identitytoolkit.googleapis.com/v1"
	identityScope      = "https://www.googleapis.com/auth/identitytoolkit"
	maxResponseBytes   = 64 << 10
)

// LoginReader reads logins from the Identity Toolkit API. The Admin SDK can't be
// used here: its GetUser drops the fields that show how a login has been used.
type LoginReader struct {
	client *http.Client
	url    string
}

var _ invitation.LoginReader = (*LoginReader)(nil)

// NewLoginReader uses Application Default Credentials, or the Auth emulator when
// emulatorHost is set.
func NewLoginReader(ctx context.Context, projectID, emulatorHost string) (*LoginReader, error) {
	client, endpoint, err := identityToolkit(ctx, projectID, emulatorHost, "accounts:lookup")
	if err != nil {
		return nil, fmt.Errorf("login reader: %w", err)
	}
	return &LoginReader{client: client, url: endpoint}, nil
}

// identityToolkit returns an authorized client and the URL of one project method.
func identityToolkit(ctx context.Context, projectID, emulatorHost, method string) (*http.Client, string, error) {
	if projectID == "" {
		return nil, "", errors.New("project ID is required")
	}
	base := identityToolkitURL
	client := &http.Client{Transport: emulatorAuth{}}
	if emulatorHost != "" {
		base = "http://" + emulatorHost + "/identitytoolkit.googleapis.com/v1"
	} else {
		var err error
		if client, _, err = htransport.NewClient(ctx, option.WithScopes(identityScope)); err != nil {
			return nil, "", fmt.Errorf("authorize: %w", err)
		}
	}
	return client, base + "/projects/" + url.PathEscape(projectID) + "/" + method, nil
}

// emulatorAuth sends the fixed credential the Auth emulator accepts as an admin.
type emulatorAuth struct{}

func (emulatorAuth) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer owner")
	return http.DefaultTransport.RoundTrip(r) //nolint:wrapcheck // Transparent transport.
}

type lookupResponse struct {
	Users []struct {
		UID              string `json:"localId"`
		Email            string `json:"email"`
		EmailVerified    bool   `json:"emailVerified"`
		Disabled         bool   `json:"disabled"`
		CreatedAt        int64  `json:"createdAt,string"`
		ProviderUserInfo []struct {
			ProviderID string `json:"providerId"`
		} `json:"providerUserInfo"`
		EmailLinkSignin bool `json:"emailLinkSignin"`
		// Callers without access to hashes get a fixed placeholder, so never
		// compare or log the value.
		PasswordHash string `json:"passwordHash"`
		// Stays after the password is removed.
		PasswordUpdatedAt json.RawMessage `json:"passwordUpdatedAt"`
	} `json:"users"`
}

// Login returns the current login. Errors never include the response, which holds
// the address and may hold a password hash.
func (l *LoginReader) Login(ctx context.Context, uid string) (*invitation.Login, error) {
	body, err := json.Marshal(map[string][]string{"localId": {uid}})
	if err != nil {
		return nil, fmt.Errorf("encode login lookup: %w", err)
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, l.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create login lookup: %w", err)
	}
	r.Header.Set("Content-Type", "application/json")
	response, err := l.client.Do(r)
	if err != nil {
		return nil, fmt.Errorf("look up login: %w", err)
	}
	defer response.Body.Close() //nolint:errcheck // Read-only response.
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("look up login: status %d", response.StatusCode)
	}
	var found lookupResponse
	if err = json.NewDecoder(io.LimitReader(response.Body, maxResponseBytes)).Decode(&found); err != nil {
		return nil, errors.New("look up login: unreadable response")
	}
	if len(found.Users) != 1 || found.Users[0].UID != uid || found.Users[0].CreatedAt <= 0 {
		return nil, errors.New("look up login: missing or incomplete login")
	}
	user := &found.Users[0]
	login := &invitation.Login{
		Email: user.Email, EmailVerified: user.EmailVerified, Disabled: user.Disabled,
		CreatedAt: time.UnixMilli(user.CreatedAt), UsedEmailLink: user.EmailLinkSignin,
		EverHadPassword: user.PasswordHash != "" || len(user.PasswordUpdatedAt) > 0,
	}
	for _, provider := range user.ProviderUserInfo {
		login.Providers = append(login.Providers, provider.ProviderID)
	}
	return login, nil
}
