package storetest

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/store"
)

// A copied ledger is what store.Open would have made: the schema, its version, every row the
// migrations write, and the file's mode. The new one is made in a later second than the copied one,
// so a migration that writes the time, or anything random, reds this: the copies would all carry
// the first test's value.
func TestOpen_ACopyIsWhatANewLedgerIs(t *testing.T) {
	copied := filepath.Join(t.TempDir(), "jobs.db")
	write(t, copied)
	time.Sleep(1100 * time.Millisecond) // SQLite's clock functions count whole seconds

	created := filepath.Join(t.TempDir(), "jobs.db")
	s, err := store.Open(created)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	got, want := dump(t, copied), dump(t, created)
	if got != want {
		t.Errorf("a copied ledger differs from a new one\n--- copied ---\n%s\n--- new ---\n%s", got, want)
	}
	if !strings.Contains(want, "table jobs") || strings.Contains(want, "user_version 0\n") {
		t.Fatalf("the dump does not show a migrated ledger, so the comparison proves nothing:\n%s", want)
	}
}

// Each caller has a ledger of its own: what one test writes is in no other's.
func TestOpen_NothingWrittenToOneCopyIsInTheNext(t *testing.T) {
	ctx := context.Background()
	if ok, err := Open(t, filepath.Join(t.TempDir(), "jobs.db")).Claim(ctx, "/media/a.mkv", "1:1", "w", 1, store.DecisionInputs{}); err != nil || !ok {
		t.Fatalf("Claim: %v, %v", ok, err)
	}
	second := Open(t, filepath.Join(t.TempDir(), "jobs.db"))
	if steps := second.MigrationReport(); len(steps) != 0 {
		t.Errorf("opening a copy ran %d migrations, want 0: it is not at the current schema", len(steps))
	}
	rows, err := second.List(ctx, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("a second ledger starts with %d rows, want 0", len(rows))
	}
}

// dump renders a closed ledger: the file's mode, the schema version, every object of the schema and
// every row of every table.
func dump(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	out := &strings.Builder{}
	fmt.Fprintf(out, "mode %v\n", info.Mode())
	for _, v := range query(t, db, `PRAGMA user_version`) {
		fmt.Fprintf(out, "user_version %s\n", v)
	}
	for _, v := range query(t, db, `PRAGMA journal_mode`) {
		fmt.Fprintf(out, "journal_mode %s\n", v)
	}
	for _, v := range query(t, db, `SELECT type || ' ' || name || ' ' || coalesce(sql, '') FROM sqlite_master ORDER BY type, name`) {
		fmt.Fprintln(out, v)
	}
	for _, table := range query(t, db, `SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`) {
		for _, row := range query(t, db, `SELECT * FROM "`+table+`"`) {
			fmt.Fprintf(out, "row of %s: %s\n", table, row)
		}
	}
	return out.String()
}

// query returns each row with its columns joined.
func query(t *testing.T, db *sql.DB, q string) []string {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = fmt.Sprint(v)
		}
		out = append(out, strings.Join(parts, " | "))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
