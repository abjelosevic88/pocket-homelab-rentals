package store

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

// TestFireflyColumnOnOldDatabase: an install that ran 0001 before Firefly
// III was added has a payments table without firefly_tx_ref, and the store
// never re-runs a migration it has recorded. Opening such a database must
// run the migration that adds the column, and reading an old payment (its
// column list names firefly_tx_ref) must work afterwards.
func TestFireflyColumnOnOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")

	// A database created with only 0001, one payment already in it. The raw
	// connection has no foreign_keys pragma, so the row needs no parents.
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	body, err := migrationFS.ReadFile("migrations/0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(body)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO schema_migrations (name, applied_at) VALUES ('0001_init.sql', ?)`, Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO payments (user_id, lease_id, date, amount, currency, method, note, money_tx_ref, money_found, source_app, client_key) VALUES (1, 1, '2026-12-01', 65000, 'EUR', 'bank', '', '', 0, '', '')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Opening it runs the migrations that are missing: 0002 adds the column.
	s, err := Open(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("opening the old database: %v", err)
	}
	defer s.Close()

	p, err := s.GetPayment(context.Background(), 1, 1)
	if err != nil {
		t.Fatalf("reading the payment from the old database: %v", err)
	}
	if p.FireflyTxRef != "" {
		t.Fatalf("an old payment should carry no Firefly transaction, got %q", p.FireflyTxRef)
	}
}
