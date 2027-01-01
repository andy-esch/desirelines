//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"testing"

	firebaseadapter "github.com/andy-esch/desirelines/packages/apigateway/adapters/firebase"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/accountmove"
)

// emulator sends one JSON request to a local emulator and returns its status.
func emulator(t *testing.T, method, url, token string, body, result any) int {
	t.Helper()
	var encoded []byte
	var err error
	if body != nil {
		if encoded, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	r, err := http.NewRequestWithContext(t.Context(), method, url, bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if result != nil {
		if err = json.Unmarshal(data, result); err != nil {
			t.Fatalf("%s: %s: %v", url, data, err)
		}
	}
	return response.StatusCode
}

// A login made by a real emailed link can move, then use the account through the
// security rules. The old login's session can't.
func TestMoveWithARealEmailedLink(t *testing.T) {
	m := newMovingAccount(t)
	deleteAuthUser(m.ctx, t, m.auth, movedUID) // Its address is needed for the real login.
	authHost := "http://" + os.Getenv("FIREBASE_AUTH_EMULATOR_HOST")
	accounts := authHost + "/identitytoolkit.googleapis.com/v1/accounts:"

	customToken, err := m.auth.CustomToken(m.ctx, ownerUID)
	if err != nil {
		t.Fatal(err)
	}
	var old, login struct{ IDToken, LocalID string }
	emulator(t, http.MethodPost, accounts+"signInWithCustomToken?key=fake", "", map[string]any{"token": customToken, "returnSecureToken": true}, &old)
	emulator(t, http.MethodPost, accounts+"sendOobCode?key=fake", "", map[string]any{
		"requestType": "EMAIL_SIGNIN", "email": movedEmail, "continueUrl": "https://app.example.com/auth/email", "canHandleCodeInApp": true,
	}, nil)
	var sent struct {
		OOBCodes []struct{ Email, OOBCode string }
	}
	emulator(t, http.MethodGet, authHost+"/emulator/v1/projects/"+testProject+"/oobCodes", "", nil, &sent)
	code := ""
	for _, message := range sent.OOBCodes {
		if message.Email == movedEmail {
			code = message.OOBCode // The newest is last.
		}
	}
	emulator(t, http.MethodPost, accounts+"signInWithEmailLink?key=fake", "", map[string]any{"email": movedEmail, "oobCode": code}, &login)
	if old.IDToken == "" || login.IDToken == "" {
		t.Fatalf("sign-in failed: old %t, new %t, code %t", old.IDToken != "", login.IDToken != "", code != "")
	}
	t.Cleanup(func() { deleteAuthUser(context.WithoutCancel(t.Context()), t, m.auth, login.LocalID) })

	reader, err := firebaseadapter.NewLoginReader(m.ctx, testProject, os.Getenv("FIREBASE_AUTH_EMULATOR_HOST"))
	if err != nil {
		t.Fatal(err)
	}
	m.mover.Logins = reader
	settings := func(uid, owner, token string) int {
		t.Helper()
		url := "http://" + os.Getenv("FIRESTORE_EMULATOR_HOST") + "/v1/projects/" + testProject + "/databases/" + m.manifest.Database + "/documents/users/" + uid + "/config/v1"
		text := func(value string) map[string]any { return map[string]any{"stringValue": value} }
		return emulator(t, http.MethodPatch, url, token, map[string]any{"fields": map[string]any{
			"userId": text(owner), "schemaVersion": text("1"), "lastUpdated": text("now"),
		}}, nil)
	}
	if status := settings(ownerUID, ownerUID, old.IDToken); status != http.StatusOK {
		t.Fatalf("old login before the move: %d", status)
	}
	if status := settings(login.LocalID, login.LocalID, login.IDToken); status != http.StatusForbidden {
		t.Fatalf("new login before the move: %d", status)
	}
	record, err := m.mover.Move(m.ctx, accountmove.Pair{OldUID: ownerUID, NewUID: login.LocalID}, m.approval)
	if err != nil || record.Step != accountmove.StepRowsMoved {
		t.Fatalf("move = %+v, %v", record, err)
	}
	if status := settings(login.LocalID, login.LocalID, login.IDToken); status != http.StatusOK {
		t.Errorf("new login after the move: %d", status)
	}
	if status := settings(ownerUID, ownerUID, old.IDToken); status != http.StatusForbidden {
		t.Errorf("old login after the move: %d", status)
	}
}
