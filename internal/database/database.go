// Package database 是 CLI 钱包实例的统一 SQLite 管理器：每个数据目录
// 只有一个物理数据库文件（wallet.sqlite），由本包统一管理打开/关闭、
// 文件锁、WAL 与读写连接池。售卖目录、Connect 活动记录等各插件只声明
// 自己带前缀的业务表 Schema 并通过本包读写，禁止自行 sql.Open 或新建
// 独立业务 SQLite 文件（文件正文、密钥文件等非 SQLite 存储不在此列）。
package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// DB 是统一物理数据库句柄：单写连接串行写入 + 受控只读连接池。
type DB struct {
	Path    string
	Writer  *sql.DB
	Readers *sql.DB
	lock    *os.File
}

// Open 打开（或创建）统一数据库文件并取得独占文件锁。
func Open(ctx context.Context, path string) (*DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, err
	}
	db := &DB{Path: abs}
	fail := func(err error) (*DB, error) {
		if db.Readers != nil {
			_ = db.Readers.Close()
		}
		if db.Writer != nil {
			_ = db.Writer.Close()
		}
		if db.lock != nil {
			_ = db.lock.Close()
		}
		return nil, err
	}
	db.lock, err = os.OpenFile(abs+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fail(err)
	}
	if err := lockExclusiveNB(db.lock, "database"); err != nil {
		return fail(err)
	}
	file, err := os.OpenFile(abs, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fail(err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return fail(err)
	}
	_ = file.Close()
	u := &url.URL{Scheme: "file", Path: abs}
	db.Writer, err = sql.Open("sqlite", u.String()+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)")
	if err != nil {
		return fail(err)
	}
	db.Writer.SetMaxOpenConns(1)
	if err := db.Writer.PingContext(ctx); err != nil {
		return fail(err)
	}
	db.Readers, err = sql.Open("sqlite", u.String()+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return fail(err)
	}
	db.Readers.SetMaxOpenConns(4)
	if err := db.Readers.PingContext(ctx); err != nil {
		return fail(err)
	}
	if _, err := db.Writer.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_versions(plugin TEXT PRIMARY KEY, version INTEGER NOT NULL)`); err != nil {
		return fail(err)
	}
	return db, nil
}

// ApplySchema 在统一写连接上执行插件声明的 Schema 语句（幂等建表）。
func (db *DB) ApplySchema(ctx context.Context, statements []string) error {
	for _, stmt := range statements {
		if _, err := db.Writer.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("database schema: %w", err)
		}
	}
	return nil
}

// EnsureSchema 按版本登记初始化插件 Schema（建表与版本登记同一事务）：
//   - 未登记且所属表不存在：建表并登记声明版本；
//   - 未登记但所属表已存在：报错，禁止直接认领未知结构；
//   - 已登记版本等于声明：幂等初始化后正常返回；
//   - 已登记版本低于声明：无升级方案时拒绝（不迁移）；
//   - 已登记版本高于声明：拒绝启动，禁止降级。
func (db *DB) EnsureSchema(ctx context.Context, plugin string, version int, probeTables, statements []string) error {
	tx, err := db.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var stored int
	err = tx.QueryRowContext(ctx, `SELECT version FROM schema_versions WHERE plugin=?`, plugin).Scan(&stored)
	switch {
	case err == nil:
		if stored > version {
			return fmt.Errorf("database schema %s version %d exceeds declared %d (downgrade refused)", plugin, stored, version)
		}
		if stored < version {
			return fmt.Errorf("database schema %s version %d is below declared %d (no upgrade path)", plugin, stored, version)
		}
		for _, stmt := range statements {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("database schema %s: %w", plugin, err)
			}
		}
		return tx.Commit()
	case errors.Is(err, sql.ErrNoRows):
		for _, table := range probeTables {
			var name string
			qerr := tx.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name)
			if qerr == nil {
				return fmt.Errorf("database schema %s unregistered but table %s exists (refusing to adopt)", plugin, table)
			}
			if !errors.Is(qerr, sql.ErrNoRows) {
				return qerr
			}
		}
		for _, stmt := range statements {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("database schema %s: %w", plugin, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_versions(plugin, version) VALUES(?,?)`, plugin, version); err != nil {
			return err
		}
		return tx.Commit()
	default:
		return err
	}
}

// Close 关闭读写连接并释放文件锁。
func (db *DB) Close() error {
	errs := []error{}
	if db.Readers != nil {
		errs = append(errs, db.Readers.Close())
	}
	if db.Writer != nil {
		errs = append(errs, db.Writer.Close())
	}
	if db.lock != nil {
		errs = append(errs, db.lock.Close())
	}
	return errors.Join(errs...)
}
