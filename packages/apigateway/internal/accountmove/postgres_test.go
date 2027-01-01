package accountmove

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var errLost = errors.New("connection lost")

// scriptedTx answers each statement in turn: a []any fills a row, an int64 counts
// changed rows, and an error fails.
type scriptedTx struct {
	pgx.Tx
	answers []any
	sent    []string
}

func (s *scriptedTx) next(sql string) any {
	s.sent = append(s.sent, sql)
	if len(s.sent) > len(s.answers) {
		return errors.New("unexpected statement: " + sql)
	}
	return s.answers[len(s.sent)-1]
}

func (s *scriptedTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	switch answer := s.next(sql).(type) {
	case error:
		return pgconn.CommandTag{}, answer
	case int64:
		return pgconn.NewCommandTag(fmt.Sprintf("UPDATE %d", answer)), nil
	default:
		return pgconn.CommandTag{}, fmt.Errorf("no row count for %s", sql)
	}
}

func (s *scriptedTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	return scriptedRow{s.next(sql)}
}

type scriptedRow struct{ answer any }

func (r scriptedRow) Scan(targets ...any) error {
	if err, failed := r.answer.(error); failed {
		return err
	}
	values, ok := r.answer.([]any)
	if !ok || len(values) != len(targets) {
		return fmt.Errorf("%d values for %d targets", len(values), len(targets))
	}
	for i, target := range targets {
		reflect.ValueOf(target).Elem().Set(reflect.ValueOf(values[i]))
	}
	return nil
}

// with returns the script with one answer replaced.
func with(script []any, i int, answer any) []any {
	changed := slices.Clone(script)
	changed[i] = answer
	return changed
}

func TestMoveRowsStopsAtTheFirstProblem(t *testing.T) {
	record := &Record{OldUID: "123", NewUID: "new", Activities: 2, DeletionFences: 1}
	yes, no := []any{true}, []any{false}
	script := []any{
		yes, yes, int64(0), int64(0), // Owner, visibility, lock timeout, lock.
		[]any{int64(2), int64(1), int64(0), int64(0), int64(1), "123"}, yes, // Counts, enforcement.
		int64(2), int64(1), int64(1), // Updates.
	}
	tx := &scriptedTx{answers: script}
	if err := moveRows(t.Context(), tx, record); err != nil || len(tx.sent) != len(script) {
		t.Fatalf("sent %d statements: %v", len(tx.sent), err)
	}
	for i := range script {
		tx = &scriptedTx{answers: with(script, i, errLost)}
		if err := moveRows(t.Context(), tx, record); !errors.Is(err, errLost) || len(tx.sent) != i+1 {
			t.Errorf("failure at %d: sent %d statements: %v", i, len(tx.sent), err)
		}
	}
	for name, tc := range map[string]struct {
		at      int
		answer  any
		problem string
		sent    int
	}{
		"not the owner":       {0, no, notOwner, 1},
		"rows hidden":         {1, no, "RLS-filtered", 2},
		"not enforced":        {5, no, "isn't enforcing", 6},
		"activity slipped in": {6, int64(3), "activities changed during the move", 7},
		"fence slipped in":    {7, int64(2), "activity_deletion_fences changed during the move", 8},
		"connection gone":     {8, int64(0), "activity_connection_generations changed during the move", 9},
	} {
		tx = &scriptedTx{answers: with(script, tc.at, tc.answer)}
		if err := moveRows(t.Context(), tx, record); err == nil || !strings.Contains(err.Error(), tc.problem) || len(tx.sent) != tc.sent {
			t.Errorf("%s: sent %d statements: %v", name, len(tx.sent), err)
		}
	}
	// Once the connection names the new UID, there is nothing to update.
	tx = &scriptedTx{answers: with(script, 4, []any{int64(0), int64(0), int64(5), int64(1), int64(1), "new"})}
	if err := moveRows(t.Context(), tx, record); err != nil || len(tx.sent) != 6 {
		t.Errorf("moved already: sent %d statements: %v", len(tx.sent), err)
	}
}

func TestReadPostgresReportsEveryProblem(t *testing.T) {
	yes := []any{true}
	script := []any{yes, []any{int64(2), int64(1), false}, []any{"123", "g"}, yes} // Owner, counts, connection, enforcement.
	read := func(answers []any) (Report, error) {
		report := Report{Pair: Pair{OldUID: "123", NewUID: "new"}, Generation: "g"}
		err := readPostgres(t.Context(), &scriptedTx{answers: answers}, &report)
		return report, err
	}
	if report, err := read(script); err != nil || len(report.Problems) != 0 || report.Rows != (Rows{Activities: 2, DeletionFences: 1}) {
		t.Fatalf("report = %+v, %v", report, err)
	}
	for i := range script {
		if _, err := read(with(script, i, errLost)); !errors.Is(err, errLost) {
			t.Errorf("failure at %d: %v", i, err)
		}
	}
	for name, tc := range map[string]struct {
		at      int
		answer  any
		problem string
	}{
		"not the owner":      {0, []any{false}, notOwner},
		"new account in use": {1, []any{int64(2), int64(1), true}, "already has rows for the new UID"},
		"no connection":      {2, pgx.ErrNoRows, "missing or differs"},
		"another owner":      {2, []any{"999", "g"}, "missing or differs"},
		"another generation": {2, []any{"123", "h"}, "missing or differs"},
		"not enforced":       {3, []any{false}, "isn't enforcing"},
	} {
		if report, err := read(with(script, tc.at, tc.answer)); err != nil || len(report.Problems) != 1 || !strings.Contains(report.Problems[0], tc.problem) {
			t.Errorf("%s: problems = %q, %v", name, report.Problems, err)
		}
	}
}

func TestRequireMovedRows(t *testing.T) {
	record := &Record{OldUID: "123", NewUID: "new", Activities: 2, DeletionFences: 1}
	yes := []any{true}
	script := []any{yes, yes, []any{int64(0), int64(0), int64(2), int64(1), int64(1), "new"}, yes} // Owner, visibility, counts, enforcement.
	if err := requireMovedRows(t.Context(), &scriptedTx{answers: script}, record); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		at      int
		answer  any
		problem string
	}{
		"not the owner": {0, []any{false}, notOwner},
		"rows hidden":   {1, []any{false}, "RLS-filtered"},
		"not moved":     {2, []any{int64(2), int64(1), int64(0), int64(0), int64(1), "123"}, "still names the old UID"},
		"lost":          {2, errLost, errLost.Error()},
		"not enforced":  {3, []any{false}, "isn't enforcing"},
	} {
		if err := requireMovedRows(t.Context(), &scriptedTx{answers: with(script, tc.at, tc.answer)}, record); err == nil || !strings.Contains(err.Error(), tc.problem) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}
