//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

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

type stoppedAfterSwitch struct{}

func (stoppedAfterSwitch) Problems(context.Context, string) ([]string, error) { return nil, nil }
func (stoppedAfterSwitch) Running(context.Context, string) ([]string, error) {
	return []string{"still delivering"}, nil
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
	config := options{mode: modeMove, project: testProject, database: m.manifest.Database, move: accountmove.Pair{OldUID: ownerUID, NewUID: login.LocalID}, approval: m.approval}
	var printed bytes.Buffer
	steps := func(operations accountmove.Operations) (string, error) {
		m.output.Reset()
		printed.Reset()
		moveErr := moveOperation(m.ctx, &config, m.db, operations, io.MultiWriter(&m.output, &printed))
		names := []string{}
		for decoder := json.NewDecoder(&m.output); decoder.More(); {
			var record accountmove.Record
			if err := decoder.Decode(&record); err != nil {
				t.Fatal(err)
			}
			names = append(names, string(record.Step))
		}
		return strings.Join(names, " "), moveErr
	}
	// The command names the step it stopped at, then goes on from there.
	got, err := steps(stoppedAfterSwitch{})
	if got != "recorded switched locked_out" {
		t.Errorf("steps = %q", got)
	}
	requireErrorContains(t, err, `the last confirmed step is "locked_out"`)
	if got, err = steps(fakeOperations{}); err != nil || got != "rows_moved verified finished" {
		t.Errorf("steps = %q, %v", got, err)
	}
	if got, err = steps(fakeOperations{}); err != nil || got != "finished" {
		t.Errorf("steps after the end = %q, %v", got, err)
	}
	// The counts went with the record, so a rerun must not print zeros for them.
	if printed.String() == "" || strings.Contains(printed.String(), "activities") || !strings.Contains(printed.String(), login.LocalID) {
		t.Errorf("output after the end = %s", printed.String())
	}
	if status := settings(login.LocalID, login.LocalID, login.IDToken); status != http.StatusOK {
		t.Errorf("new login after the move: %d", status)
	}
	if status := settings(ownerUID, ownerUID, old.IDToken); status != http.StatusForbidden {
		t.Errorf("old login after the move: %d", status)
	}
}
