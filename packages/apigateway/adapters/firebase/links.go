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
	"regexp"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/signinlink"
)

// LinkMaker makes email sign-in links without sending them.
type LinkMaker struct {
	client *http.Client
	url    string
	page   string
}

var _ signinlink.LinkMaker = (*LinkMaker)(nil)

// NewLinkMaker makes links that open page, which finishes the sign-in. Its host must be
// one of the project's authorized domains.
func NewLinkMaker(ctx context.Context, projectID, emulatorHost, page string) (*LinkMaker, error) {
	client, endpoint, err := identityToolkit(ctx, projectID, emulatorHost, "accounts:sendOobCode")
	if err != nil {
		return nil, fmt.Errorf("link maker: %w", err)
	}
	return &LinkMaker{client: client, url: endpoint, page: page}, nil
}

// reasonCode is the fixed part of an error message. The rest can repeat the address.
var reasonCode = regexp.MustCompile(`^[A-Z_]+`)

// SignInLink returns a link that opens the app directly. Errors never include the
// address or the link.
func (l *LinkMaker) SignInLink(ctx context.Context, email string) (string, error) {
	body, err := json.Marshal(map[string]any{
		"requestType": "EMAIL_SIGNIN", "email": email, "continueUrl": l.page,
		"canHandleCodeInApp": true, "returnOobLink": true,
	})
	if err != nil {
		return "", errors.New("encode sign-in link request")
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, l.url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create sign-in link request: %w", err)
	}
	r.Header.Set("Content-Type", "application/json")
	response, err := l.client.Do(r)
	if err != nil {
		return "", fmt.Errorf("make sign-in link: %w", err)
	}
	defer response.Body.Close() //nolint:errcheck // Read-only response.
	var made struct {
		Link  string `json:"oobLink"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(response.Body, maxResponseBytes)).Decode(&made)
	if response.StatusCode != http.StatusOK {
		reason := reasonCode.FindString(made.Error.Message)
		if reason == "USER_DISABLED" {
			return "", fmt.Errorf("make sign-in link: login is disabled: %w", signinlink.ErrNoAccess)
		}
		return "", fmt.Errorf("make sign-in link: status %d %s", response.StatusCode, reason)
	}
	if decodeErr != nil {
		return "", errors.New("make sign-in link: unreadable response")
	}
	return l.direct(made.Link)
}

// direct skips Google's page on firebaseapp.com, which only forwards the same values to
// ours. The email then links to the site it comes from.
func (l *LinkMaker) direct(made string) (string, error) {
	link, err := url.Parse(made)
	if err != nil {
		return "", errors.New("make sign-in link: unreadable link")
	}
	from, to := link.Query(), url.Values{}
	for _, name := range []string{"apiKey", "mode", "oobCode"} {
		if from.Get(name) == "" {
			return "", fmt.Errorf("make sign-in link: link has no %s", name)
		}
		to.Set(name, from.Get(name))
	}
	if to.Get("mode") != "signIn" {
		return "", errors.New("make sign-in link: link is for something else")
	}
	return l.page + "?" + to.Encode(), nil
}
