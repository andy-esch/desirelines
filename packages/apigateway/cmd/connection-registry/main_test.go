package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/accountmove"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/connectionbootstrap"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
)

func TestRefuseBeforeCreatingClients(t *testing.T) {
	for _, args := range [][]string{
		{}, {"--project=demo-test-project"},
		{"--project=demo-test-project", "--database=test", "--mode=erase"},
		{"--project=demo-test-project", "--database=test", "--mode=freeze"},
		{"--project=demo-test-project", "--database=test", "--mode=apply", "--confirm-project=other"},
	} {
		if err := run(context.Background(), args, io.Discard); err == nil {
			t.Fatalf("accepted unsafe command: %v", args)
		}
	}
}

func TestManifestRejectsUnknownTrailingAndOversizedData(t *testing.T) {
	valid := `{"project":"demo-test-project","database":"test","postgres_target":"localhost:5432/test","operation_id":"test","reviewed_legacy_uids":true,"uids":[],"excluded":{}}`
	for name, data := range map[string]string{
		"unknown":   strings.TrimSuffix(valid, "}") + `,"unknown":true}`,
		"trailing":  valid + ` {}`,
		"oversized": valid + strings.Repeat(" ", 1<<20) + `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "manifest.json")
			if writeErr := os.WriteFile(path, []byte(data), 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
			if _, readErr := readManifest(&options{mode: modeApply, project: "demo-test-project", database: "test", manifest: path}); readErr == nil {
				t.Fatal("invalid manifest accepted")
			}
		})
	}
}

func TestManifestRejectsUnreadableAndInvalidFiles(t *testing.T) {
	root := t.TempDir()
	for name, data := range map[string]string{"empty": "", "invalid JSON": "{", "unreviewed": `{"project":"demo-test-project","database":"test","postgres_target":"localhost:5432/test","operation_id":"operation"}`} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(root, name+".json")
			if writeErr := os.WriteFile(path, []byte(data), 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
			if _, manifestErr := readManifest(&options{mode: modeApply, project: "demo-test-project", database: "test", manifest: path}); manifestErr == nil {
				t.Fatal("unreviewed manifest accepted")
			}
		})
	}
	for _, path := range []string{filepath.Join(root, "missing.json"), root} {
		if _, manifestErr := readManifest(&options{mode: modeApply, project: "demo-test-project", database: "test", manifest: path}); manifestErr == nil {
			t.Fatal("unreadable manifest accepted")
		}
	}
	if _, parseErr := parseOptions([]string{"--unknown"}); parseErr == nil {
		t.Fatal("unknown flag accepted")
	}
}

func TestMoveCheckOptions(t *testing.T) {
	target := []string{"--project=p", "--database=d"}
	pair := []string{"--old-uid=123", "--new-uid=abc"}
	if _, err := parseOptions(slices.Concat(target, pair, []string{"--mode=move-check"})); err != nil {
		t.Fatalf("a read-only check needed confirmation: %v", err)
	}
	for _, args := range [][]string{
		{"--mode=move-check"},
		{"--mode=move-check", "--old-uid=123"},
		{"--mode=move-check", "--new-uid=abc"},
		pair, // Inventory is the default mode.
		{"--old-uid=123"},
		{"--allow-missing-grant"},
	} {
		if _, err := parseOptions(slices.Concat(target, args)); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
}

var (
	moveArgs     = []string{"--mode=move", "--project=p", "--database=d", "--confirm-project=p", "--old-uid=123", "--new-uid=abc"}
	approvalArgs = []string{"--new-email=new@example.test", "--backup=before", "--postgres-target=db:5432/app", "--deliveries-held"}
	checkArgs    = []string{"--mode=move-check", "--project=p", "--database=d", "--old-uid=123", "--new-uid=abc"}
)

func TestMoveOptions(t *testing.T) {
	got, err := parseOptions(slices.Concat(moveArgs, approvalArgs))
	want := accountmove.Approval{Email: "new@example.test", Backup: "before", PostgresTarget: "db:5432/app", Paused: true}
	if err != nil || got.approval != want {
		t.Fatalf("approval = %+v, %v", got.approval, err)
	}
	for _, args := range [][]string{
		{"--mode=move", "--project=p", "--database=d", "--old-uid=123", "--new-uid=abc"}, // Unconfirmed.
		{"--mode=move", "--project=p", "--database=d", "--confirm-project=p"},
		{"--mode=move-check", "--project=p", "--database=d", "--old-uid=123", "--new-uid=abc", "--deliveries-held"},
		{"--project=p", "--database=d", "--backup=before"},
	} {
		if _, err = parseOptions(args); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
	for _, flag := range approvalArgs {
		if _, err = parseOptions(append(slices.Clone(checkArgs), flag)); err == nil {
			t.Errorf("move-check accepted %q", flag)
		}
	}
}

func TestMoveIsRefusedBeforeCreatingClients(t *testing.T) {
	t.Setenv("POSTGRES_CONNECTION_STRING", "postgresql://user@db:5432/app")
	validate := func(args ...string) error {
		t.Helper()
		config, parseErr := parseOptions(args)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		return validateMove(&config)
	}
	err := errors.Join(validate(slices.Concat(moveArgs, approvalArgs)...), validate(checkArgs...), validate("--project=p", "--database=d"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range approvalArgs {
		if err = validate(slices.Concat(moveArgs, approvalArgs[:i], approvalArgs[i+1:])...); err == nil {
			t.Errorf("accepted a move without %q", approvalArgs[i])
		}
	}
	for _, args := range [][]string{slices.Concat(moveArgs, approvalArgs), checkArgs} {
		if err = validate(append(slices.Clone(args), "--allow-missing-grant")...); err == nil || !strings.Contains(err.Error(), "only in a dev project") {
			t.Errorf("exception outside dev: %v", err)
		}
	}
	if err = run(t.Context(), moveArgs, io.Discard); err == nil || !strings.Contains(err.Error(), "a move needs") {
		t.Errorf("unapproved move: %v", err)
	}
	t.Setenv("POSTGRES_CONNECTION_STRING", "")
	if err = validate(checkArgs...); err == nil || !strings.Contains(err.Error(), "POSTGRES_CONNECTION_STRING") {
		t.Errorf("no database: %v", err)
	}
}

func TestMainCodeReturnsFailureWithoutExplicitTarget(t *testing.T) {
	previous := os.Args
	t.Cleanup(func() { os.Args = previous })
	os.Args = []string{"connection-registry"}
	if code := mainCode(); code != 1 {
		t.Fatalf("unsafe invocation exit=%d", code)
	}
}

func TestMissingDatabaseCannotProduceVerification(t *testing.T) {
	t.Setenv("POSTGRES_CONNECTION_STRING", "")
	if inventoryErr := inventoryOperation(context.Background(), &options{}, nil, activityconnection.Store{}, &connectionbootstrap.Manifest{}, io.Discard); inventoryErr == nil {
		t.Fatal("missing database configuration accepted")
	}
}
