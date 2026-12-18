// Package catalog 管理磁盘文件与内容哈希的持久映射，不保存第二份文件树。
package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	masterseed "github.com/bsv8/MasterSeed"
	clidb "github.com/bsv8/keymaster.cc-cli/internal/database"
)

// Entry 的名称、路径和长度来自磁盘；内容身份来自已完成的 SQLite 映射。
type Entry struct {
	Path         string
	RelativePath string
	Name         string
	Size         uint64
	SeedHashHex  string
	BlockCount   uint64
	Seed         []byte
	State        string
	Error        string
}

// StreamSeed 派生索引只保存已经过 SDK 认证的对象身份。可用性会在每次节目
// 报价、归档声明和节点请求时按完整文件重新验证，不能沿用普通映射的长度缓存。
var (
	ErrProgramNotFound    = errors.New("catalog: StreamSeed program not found")
	ErrProgramUnverified  = errors.New("catalog: StreamSeed program failed fresh verification")
	ErrNodeNotFound       = errors.New("catalog: StreamSeed node not found")
	ErrSequenceConflict   = errors.New("catalog: StreamSeed node sequence conflict")
	ErrContentUnavailable = errors.New("catalog: StreamSeed content is unavailable")
)

// Program 是节目索引中的完整文件映射。
type Program struct {
	Entry
}

// Node 是节目索引中的一个已认证 DATA/END 完整文件。
type Node struct {
	Entry
	ProgramSeedHash  string
	NodeSeedHash     string
	NodeID           uint64
	Kind             uint64
	PreviousSeedHash string
}

// StreamState 是当前可用节点推导出的连续链状态；node_id 在 SQLite 中始终为十进制 TEXT。
type StreamState struct {
	HasEnd             bool
	EndNodeID          uint64
	EndNodeSeed        string
	Contiguous         bool
	ConflictCount      int
	LatestNodeID       uint64
	LatestNodeSeedHash string
}

// StreamNotification 是当前通过完整文件重验的最新可售节点。
type StreamNotification struct {
	StreamID               string
	NodeID                 uint64
	NodeSeedHash           string
	ChannelPublisherKeyHex string
}

// Failure 是一次实际文件访问或索引计算失败，不等价于文件已删除。
type Failure struct{ Path, Reason string }

// Report 区分新计算、复用和移除，不把缓存复用说成重新读取文件。
type Report struct {
	Indexed  int       `json:"indexed"`
	Reused   int       `json:"reused"`
	Removed  int       `json:"removed"`
	Failures []Failure `json:"failures"`
}

type mutation struct {
	ctx   context.Context
	apply func(*sql.Tx) error
	done  chan error
}

// Database is the Sell plugin's view over the shared wallet SQLite
// (physical file owned by internal/database) and its serial write queue.
// Its tables carry the sell_ prefix inside the unified database.
type Database struct {
	db       *clidb.DB
	jobs     chan mutation
	finished chan struct{}
}

// Catalog is a root-scoped view; closing it never closes other roots' database.
type Catalog struct {
	*Database
	Root      string
	rootID    string
	rootLock  *os.File
	lifecycle sync.RWMutex
	closed    bool
	refreshMu sync.RWMutex
	faultsMu  sync.RWMutex
	faults    map[string]string
}

// NewDatabase 在统一物理数据库上初始化售卖表（sell_ 前缀）并启动写队列。
// 物理文件、连接与生命周期归 internal/database，本类型只拥有售卖业务写入队列。
func NewDatabase(ctx context.Context, shared *clidb.DB) (*Database, error) {
	if shared == nil {
		return nil, errors.New("catalog: shared database required")
	}
	// Schema 版本登记与建表在统一管理器同一事务内完成；随后才启动写队列，
	// 所有业务写入仍经队列串行执行，不存在第二条业务写路径。
	if err := shared.EnsureSchema(ctx, "sell", 1, []string{"sell_mappings", "sell_catalog_meta", "sell_programs", "sell_nodes", "sell_stream_state"}, []string{`CREATE TABLE IF NOT EXISTS sell_catalog_meta (root_id TEXT PRIMARY KEY, root TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS sell_mappings (root_id TEXT NOT NULL, path TEXT NOT NULL, size INTEGER NOT NULL, seed_hash TEXT NOT NULL, blocks INTEGER NOT NULL, seed BLOB NOT NULL, PRIMARY KEY(root_id,path));
CREATE INDEX IF NOT EXISTS sell_mappings_seed ON sell_mappings(root_id,seed_hash,path);
CREATE TABLE IF NOT EXISTS sell_programs (
 root_id TEXT NOT NULL,
 program_seed_hash TEXT NOT NULL,
 path TEXT NOT NULL,
 size INTEGER NOT NULL,
 available INTEGER NOT NULL,
 PRIMARY KEY(root_id,program_seed_hash)
);
CREATE TABLE IF NOT EXISTS sell_nodes (
 root_id TEXT NOT NULL,
 program_seed_hash TEXT NOT NULL,
 node_id TEXT NOT NULL,
 node_seed_hash TEXT NOT NULL,
 path TEXT NOT NULL,
 size INTEGER NOT NULL,
 kind INTEGER NOT NULL,
 refs_json TEXT NOT NULL,
 conflict INTEGER NOT NULL,
 available INTEGER NOT NULL,
 PRIMARY KEY(root_id,program_seed_hash,node_id,node_seed_hash)
);
CREATE INDEX IF NOT EXISTS sell_nodes_program ON sell_nodes(root_id,program_seed_hash,node_id);
CREATE TABLE IF NOT EXISTS sell_stream_state (
 root_id TEXT NOT NULL,
 program_seed_hash TEXT NOT NULL,
 has_end INTEGER NOT NULL,
 end_node_id TEXT NOT NULL,
 end_node_seed_hash TEXT NOT NULL,
 contiguous INTEGER NOT NULL,
 conflict_count INTEGER NOT NULL,
 latest_node_id TEXT NOT NULL,
 latest_node_seed_hash TEXT NOT NULL,
 PRIMARY KEY(root_id,program_seed_hash)
);`}); err != nil {
		return nil, err
	}
	c := &Database{db: shared, jobs: make(chan mutation, 64), finished: make(chan struct{})}
	go c.writeLoop()
	return c, nil
}

// OpenRoot binds an immutable root ID to its canonical sale directory.
// The caller owns Database for longer than every root view and in-flight session.
func (d *Database) OpenRoot(ctx context.Context, id, root string) (*Catalog, error) {
	if id == "" {
		return nil, errors.New("catalog: root ID required")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("catalog: root is not a directory")
	}
	relative, err := filepath.Rel(root, d.db.Path)
	if err != nil {
		return nil, err
	}
	if relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, errors.New("catalog: database must be outside the sale directory")
	}
	lock, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	if err = lockExclusiveNB(lock, "sale directory"); err != nil {
		lock.Close()
		return nil, err
	}
	err = d.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO sell_catalog_meta(root_id,root) VALUES(?,?)", id, root); err != nil {
			return err
		}
		var saved string
		if err := tx.QueryRowContext(ctx, "SELECT root FROM sell_catalog_meta WHERE root_id=?", id).Scan(&saved); err != nil {
			return err
		}
		if saved != root {
			return errors.New("catalog: root ID belongs to a different sale directory")
		}
		return nil
	})
	if err != nil {
		lock.Close()
		return nil, err
	}
	return &Catalog{Database: d, Root: root, rootID: id, rootLock: lock, faults: map[string]string{}}, nil
}

// Close stops the sell write queue. The shared physical database is owned
// and closed by the daemon's unified database manager, not here.
func (d *Database) Close() error {
	close(d.jobs)
	<-d.finished
	return nil
}

// writeLoop 只执行短事务；大文件读取和哈希计算在事务外，提交时只核对文件属性。
func (c *Database) writeLoop() {
	defer close(c.finished)
	for job := range c.jobs {
		tx, err := c.db.Writer.BeginTx(job.ctx, nil)
		if err == nil {
			err = job.apply(tx)
			if err == nil {
				err = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
		}
		job.done <- err
	}
}

func (c *Database) write(ctx context.Context, apply func(*sql.Tx) error) error {
	job := mutation{ctx: ctx, apply: apply, done: make(chan error, 1)}
	select {
	case c.jobs <- job:
	case <-ctx.Done():
		return ctx.Err()
	}
	// 已入队的操作必须明确完成后才返回，避免退出时留下不确定写入。
	return <-job.done
}

// Close 等待已进入的查询/刷新及写队列结束，再释放数据库和目录锁。
func (c *Catalog) Close() error {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return c.rootLock.Close()
}

// walk 直接列磁盘；目录读取失败必须向上传播，不能清空数据库映射。
func (c *Catalog) walk(ctx context.Context) ([]*Entry, error) {
	entries := []*Entry{}
	err := filepath.WalkDir(c.Root, func(path string, item fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if item.IsDir() {
			if path != c.Root && strings.HasPrefix(item.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if item.Type()&os.ModeSymlink != 0 || strings.HasPrefix(item.Name(), ".") || strings.HasSuffix(item.Name(), ".km") {
			return nil
		}
		relative, err := filepath.Rel(c.Root, path)
		if err != nil {
			return err
		}
		entry := &Entry{Path: path, RelativePath: filepath.ToSlash(relative), Name: item.Name(), State: "unindexed"}
		info, err := item.Info()
		if err != nil {
			entry.State = "failed"
			entry.Error = err.Error()
			entries = append(entries, entry)
			return nil
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return nil
		}
		entry.Size = uint64(info.Size())
		entries = append(entries, entry)
		return nil
	})
	sort.Slice(entries, func(i, j int) bool { return entries[i].RelativePath < entries[j].RelativePath })
	return entries, err
}

// List 每次列文件系统，再关联已索引元数据；不计算哈希，不读取所有 Seed。
func (c *Catalog) List(ctx context.Context) ([]*Entry, error) {
	c.lifecycle.RLock()
	defer c.lifecycle.RUnlock()
	if c.closed {
		return nil, errors.New("catalog: closed")
	}
	entries, err := c.walk(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := c.db.Readers.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, entry := range entries {
		if entry.Error != "" {
			continue
		}
		err := tx.QueryRowContext(ctx, "SELECT seed_hash,blocks FROM sell_mappings WHERE root_id=? AND path=? AND size=?", c.rootID, entry.RelativePath, entry.Size).Scan(&entry.SeedHashHex, &entry.BlockCount)
		if err == nil {
			entry.State = "ready"
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		c.faultsMu.RLock()
		fault := c.faults[entry.RelativePath]
		c.faultsMu.RUnlock()
		if fault != "" {
			entry.State = "failed"
			entry.Error = fault
		}
	}
	return entries, tx.Commit()
}

// Preferred 按哈希查数据库并检查磁盘路径和长度；不会重算已有文件哈希。
func (c *Catalog) Preferred(ctx context.Context, hash string) (*Entry, error) {
	c.lifecycle.RLock()
	defer c.lifecycle.RUnlock()
	if c.closed {
		return nil, errors.New("catalog: closed")
	}
	rows, err := c.db.Readers.QueryContext(ctx, "SELECT path,size,seed_hash,blocks,seed FROM sell_mappings WHERE root_id=? AND seed_hash=? ORDER BY path", c.rootID, hash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		entry := &Entry{State: "ready"}
		if err := rows.Scan(&entry.RelativePath, &entry.Size, &entry.SeedHashHex, &entry.BlockCount, &entry.Seed); err != nil {
			return nil, err
		}
		entry.Path = filepath.Join(c.Root, filepath.FromSlash(entry.RelativePath))
		entry.Name = filepath.Base(entry.Path)
		c.faultsMu.RLock()
		fault := c.faults[entry.RelativePath]
		c.faultsMu.RUnlock()
		if fault != "" {
			continue
		}
		info, err := os.Lstat(entry.Path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || uint64(info.Size()) != entry.Size {
			continue
		}
		return entry, nil
	}
	return nil, rows.Err()
}

// Refresh 只以路径和长度判断变化；force 是用户显式要求重算所有内容。
func (c *Catalog) Refresh(ctx context.Context, force bool) (Report, error) {
	c.lifecycle.RLock()
	defer c.lifecycle.RUnlock()
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	report := Report{Failures: []Failure{}}
	if c.closed {
		return report, errors.New("catalog: closed")
	}
	entries, err := c.walk(ctx)
	if err != nil {
		return report, err
	}
	seen := map[string]bool{}
	faults := map[string]string{}
	defer func() { c.faultsMu.Lock(); c.faults = faults; c.faultsMu.Unlock() }()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		seen[entry.RelativePath] = true
		var savedSize uint64
		err := c.db.Readers.QueryRowContext(ctx, "SELECT size FROM sell_mappings WHERE root_id=? AND path=?", c.rootID, entry.RelativePath).Scan(&savedSize)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return report, err
		}
		if entry.Error != "" {
			faults[entry.RelativePath] = entry.Error
			report.Failures = append(report.Failures, Failure{entry.RelativePath, entry.Error})
			continue
		}
		if !force && err == nil && savedSize == entry.Size {
			report.Reused++
			continue
		}
		// 先撤下旧身份，再计算；计算失败不能继续发布旧映射。
		if err := c.write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM sell_mappings WHERE root_id=? AND path=?", c.rootID, entry.RelativePath)
			return err
		}); err != nil {
			return report, err
		}
		if err := indexFile(ctx, entry); err != nil {
			faults[entry.RelativePath] = err.Error()
			report.Failures = append(report.Failures, Failure{entry.RelativePath, err.Error()})
			continue
		}
		err = c.write(ctx, func(tx *sql.Tx) error {
			info, err := os.Lstat(entry.Path)
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || uint64(info.Size()) != entry.Size {
				return errors.New("catalog: source length changed before publishing")
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO sell_mappings(root_id,path,size,seed_hash,blocks,seed) VALUES(?,?,?,?,?,?)", c.rootID, entry.RelativePath, entry.Size, entry.SeedHashHex, entry.BlockCount, entry.Seed)
			return err
		})
		if err != nil {
			return report, err
		}
		report.Indexed++
	}
	// 仅完整列目录成功后清理消失路径，不据数据库构建文件树。
	err = c.write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT path FROM sell_mappings WHERE root_id=?", c.rootID)
		if err != nil {
			return err
		}
		removed := []string{}
		for rows.Next() {
			var path string
			if err := rows.Scan(&path); err != nil {
				rows.Close()
				return err
			}
			if !seen[path] {
				removed = append(removed, path)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, path := range removed {
			if _, err := tx.ExecContext(ctx, "DELETE FROM sell_mappings WHERE root_id=? AND path=?", c.rootID, path); err != nil {
				return err
			}
		}
		report.Removed = len(removed)
		return nil
	})
	if err != nil {
		return report, err
	}
	if err := c.rebuildStreamSeedIndexes(ctx); err != nil {
		return report, err
	}
	return report, nil
}

// indexFile 只处理新增、长度变化或显式重算的文件；不以 mtime 判断变化。
func indexFile(ctx context.Context, entry *Entry) error {
	file, err := os.Open(entry.Path)
	if err != nil {
		return err
	}
	defer file.Close()
	var seed bytes.Buffer
	info, err := masterseed.CreateSeed(ctx, file, &seed)
	if err != nil {
		return err
	}
	current, err := file.Stat()
	if err != nil {
		return err
	}
	if uint64(current.Size()) != entry.Size {
		return errors.New("catalog: source length changed while indexing")
	}
	entry.SeedHashHex = info.SeedHashHex
	entry.BlockCount = info.BlockCount
	entry.Seed = seed.Bytes()
	return nil
}

// ReadBlock 从实际文件读取一块并验证交付哈希，不重新计算整文件身份。
func (c *Catalog) ReadBlock(ctx context.Context, entry *Entry, hash []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for index := uint64(0); index < entry.BlockCount; index++ {
		expected, err := masterseed.ReadBlockHash(ctx, bytes.NewReader(entry.Seed), uint64(len(entry.Seed)), index)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(expected.Bytes(), hash) {
			continue
		}
		size, err := masterseed.ExpectedBlockSize(entry.Size, index)
		if err != nil {
			return nil, err
		}
		file, err := os.Open(entry.Path)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		if uint64(info.Size()) != entry.Size {
			return nil, errors.New("catalog: source length changed")
		}
		buffer := make([]byte, size)
		if _, err := file.ReadAt(buffer, int64(index)*masterseed.BlockSize); err != nil {
			return nil, err
		}
		actual := sha256.Sum256(buffer)
		if !bytes.Equal(actual[:], hash) {
			return nil, errors.New("catalog: block content does not match requested hash")
		}
		return buffer, nil
	}
	return nil, fmt.Errorf("catalog: block %x is not part of seed %s", hash, entry.SeedHashHex)
}
