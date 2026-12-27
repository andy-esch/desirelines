package main

import (
	"io"
	"os"
	"testing"
	"time"
)

func issueArgs(extra ...string) []string {
	return append([]string{"issue", "--project=demo", "--database=test", "--confirm-project=demo", "--email=New@Example.com", "--app-url=https://app.example.com"}, extra...)
}

func TestParseOptions(t *testing.T) {
	got, err := parseOptions(issueArgs())
	if err != nil {
		t.Fatal(err)
	}
	if got.email != "new@example.com" || got.ttl != 7*24*time.Hour || got.signInURL != "https://app.example.com/auth/email" {
		t.Errorf("options = %+v", got)
	}
	if _, err = parseOptions([]string{"list", "--project=demo", "--database=test"}); err != nil {
		t.Errorf("list: %v", err)
	}
	if _, err = parseOptions([]string{"revoke", "--project=demo", "--database=test", "--confirm-project=demo", "--email=a@example.com"}); err != nil {
		t.Errorf("revoke: %v", err)
	}
}

func TestRefusesUnsafeArguments(t *testing.T) {
	for name, args := range map[string][]string{
		"nothing":         {},
		"unknown mode":    {"delete", "--project=demo", "--database=test"},
		"no target":       {"list"},
		"no confirmation": {"revoke", "--project=demo", "--database=test", "--email=a@example.com"},
		"wrong project":   issueArgs("--confirm-project=other"),
		"bad email":       issueArgs("--email=Name <a@example.com>"),
		"no lifetime":     issueArgs("--ttl-days=0"),
		"long lifetime":   issueArgs("--ttl-days=31"),
		"no issuer":       issueArgs("--issued-by="),
		"plain http":      issueArgs("--app-url=http://app.example.com"),
		"app path":        issueArgs("--app-url=https://app.example.com/path"),
		"extra argument":  issueArgs("extra"),
		"unknown flag":    issueArgs("--force"),
	} {
		if err := run(t.Context(), args, io.Discard); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRefusesMixedEmulators(t *testing.T) {
	t.Setenv("FIRESTORE_EMULATOR_HOST", "")
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "localhost:9099")
	if err := run(t.Context(), issueArgs(), io.Discard); err == nil {
		t.Fatal("accepted a real database with an emulated login check")
	}
}

func TestMainCodeReportsFailure(t *testing.T) {
	previous := os.Args
	t.Cleanup(func() { os.Args = previous })
	os.Args = []string{"identity-invite"}
	if code := mainCode(); code != 1 {
		t.Errorf("exit = %d", code)
	}
}
