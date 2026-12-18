package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func openTempDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(context.Background(), filepath.Join(t.TempDir(), "wallet.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestEnsureSchemaFirstCreateAndRepeat(t *testing.T) {
	ctx := context.Background()
	db := openTempDB(t)
	stmts := []string{`CREATE TABLE IF NOT EXISTS demo_items(id TEXT PRIMARY KEY)`}
	if err := db.EnsureSchema(ctx, "demo", 1, []string{"demo_items"}, stmts); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := db.Writer.QueryRow(`SELECT version FROM schema_versions WHERE plugin='demo'`).Scan(&version); err != nil || version != 1 {
		t.Fatalf("version = %d err=%v", version, err)
	}
	// 重复启动（同版本）正常初始化，不报错。
	if err := db.EnsureSchema(ctx, "demo", 1, []string{"demo_items"}, stmts); err != nil {
		t.Fatal(err)
	}
	// 已登记高版本拒绝降级声明执行（版本冲突）。
	if err := db.EnsureSchema(ctx, "demo", 0, nil, nil); err == nil {
		t.Fatal("lower declared version accepted")
	}
}

func TestEnsureSchemaRefusesAdoptExistingTables(t *testing.T) {
	ctx := context.Background()
	db := openTempDB(t)
	if _, err := db.Writer.Exec(`CREATE TABLE demo_items(id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	err := db.EnsureSchema(ctx, "demo", 1, []string{"demo_items"}, []string{`CREATE TABLE IF NOT EXISTS demo_items(id TEXT PRIMARY KEY)`})
	if err == nil {
		t.Fatal("unregistered existing table was adopted")
	}
}

func TestEnsureSchemaLowerStoredVersionRejected(t *testing.T) {
	ctx := context.Background()
	db := openTempDB(t)
	if err := db.EnsureSchema(ctx, "demo", 1, []string{"demo_items"}, []string{`CREATE TABLE IF NOT EXISTS demo_items(id TEXT PRIMARY KEY)`}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureSchema(ctx, "demo", 2, nil, []string{`CREATE TABLE IF NOT EXISTS demo_items2(id TEXT PRIMARY KEY)`}); err == nil {
		t.Fatal("upgrade without migration path was accepted")
	}
	// 拒绝后不应留下新表（事务回滚）。
	var name string
	err := db.Writer.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='demo_items2'`).Scan(&name)
	if err != sql.ErrNoRows {
		t.Fatalf("upgrade table leaked: %q err=%v", name, err)
	}
}

func TestEnsureSchemaStatementFailureRollback(t *testing.T) {
	ctx := context.Background()
	db := openTempDB(t)
	err := db.EnsureSchema(ctx, "demo", 1, []string{"demo_items"}, []string{
		`CREATE TABLE demo_items(id TEXT PRIMARY KEY)`,
		`INSERT INTO no_such_table VALUES(1)`,
	})
	if err == nil {
		t.Fatal("bad statement accepted")
	}
	var name string
	if qerr := db.Writer.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='demo_items'`).Scan(&name); qerr != sql.ErrNoRows {
		t.Fatalf("partial table leaked: %q err=%v", name, qerr)
	}
	var version int
	if qerr := db.Writer.QueryRow(`SELECT version FROM schema_versions WHERE plugin='demo'`).Scan(&version); qerr != sql.ErrNoRows {
		t.Fatalf("version leaked: %d err=%v", version, qerr)
	}
}
