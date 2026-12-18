package catalog

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	clidb "github.com/bsv8/keymaster.cc-cli/internal/database"
)

// TestUnifiedDatabaseCatalogRoundtrip verifies the sell tables live in the
// shared wallet database (sell_ prefix) and indexing a root works end to end.
func TestUnifiedDatabaseCatalogRoundtrip(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	shared, err := clidb.Open(ctx, filepath.Join(dir, "wallet.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shared.Close() }()
	db, err := NewDatabase(ctx, shared)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	root := filepath.Join(dir, "sellroot")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello unified database"), 0o600); err != nil {
		t.Fatal(err)
	}
	cat, err := db.OpenRoot(ctx, "root-1", root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cat.Close() }()
	report, err := cat.Refresh(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if report.Indexed != 1 {
		t.Fatalf("indexed = %d, failures=%v", report.Indexed, report.Failures)
	}
	entries, err := cat.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].RelativePath != "hello.txt" || entries[0].SeedHashHex == "" {
		t.Fatalf("entries mismatch: %+v", entries)
	}
	// Physical tables use the sell_ prefix in the shared database.
	var name string
	row := shared.Writer.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='sell_mappings'`)
	if err := row.Scan(&name); err != nil || name != "sell_mappings" {
		t.Fatalf("sell_mappings table missing: %q err=%v", name, err)
	}
}

func TestRejectUnregisteredSellTables(t *testing.T) {
	for _, name := range []string{"sell_programs", "sell_nodes", "sell_stream_state"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db, err := clidb.Open(ctx, filepath.Join(t.TempDir(), "wallet.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Writer.Exec("CREATE TABLE " + name + "(id TEXT)"); err != nil {
				t.Fatal(err)
			}
			if _, err := NewDatabase(ctx, db); err == nil || !strings.Contains(err.Error(), "unregistered") {
				t.Fatalf("expected unregistered table refusal, got %v", err)
			}
		})
	}
}
