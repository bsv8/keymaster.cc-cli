package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	bitfsdebug "github.com/bsv8/BitFSProtocol/debug"
	"github.com/bsv8/StreamSeed/node"
	"github.com/bsv8/StreamSeed/program"
	streamprotocol "github.com/bsv8/StreamSeed/protocol"
	streamwire "github.com/bsv8/StreamSeed/wire"
	"github.com/fxamacker/cbor/v2"
)

const emptyStreamSeedHash = "0000000000000000000000000000000000000000000000000000000000000000"

type streamMapping struct {
	path       string
	size       uint64
	seedHash   string
	blockCount uint64
}

type streamNodeRecord struct {
	streamMapping
	programSeedHash string
	nodeSeedHash    string
	nodeID          uint64
	kind            uint64
	refsJSON        string
	conflict        bool
	available       bool
}

type streamProgramRecord struct {
	streamMapping
	available bool
}

// rebuildStreamSeedIndexes 先认证全部节目单，再以其 VerifiedProgram 认证节点。
// 文件读取和 SDK 验证均在写事务外；最终派生索引在一个短事务内原子替换。
func (c *Catalog) rebuildStreamSeedIndexes(ctx context.Context) error {
	rows, err := c.db.Readers.QueryContext(ctx, "SELECT path,size,seed_hash,blocks FROM sell_mappings WHERE root_id=? ORDER BY path", c.rootID)
	if err != nil {
		return err
	}
	mappings := make([]streamMapping, 0)
	for rows.Next() {
		var item streamMapping
		if err := rows.Scan(&item.path, &item.size, &item.seedHash, &item.blockCount); err != nil {
			rows.Close()
			return err
		}
		mappings = append(mappings, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}

	verifiedPrograms := make(map[string]program.VerifiedProgram)
	programRecords := make(map[string]streamProgramRecord)
	priorConflicts, err := c.loadPriorStreamConflicts(ctx)
	if err != nil {
		return err
	}
	for _, mapping := range mappings {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, ok, err := readStreamCandidate(ctx, filepath.Join(c.Root, filepath.FromSlash(mapping.path)), mapping.size)
		if err != nil || !ok {
			continue
		}
		_, kind, err := streamwire.ReadVersionKind(data)
		if err != nil || kind != streamprotocol.KindProgramInfo {
			continue
		}
		streamID, err := streamprotocol.ParseStreamIDHex(mapping.seedHash)
		if err != nil {
			continue
		}
		verified, err := program.VerifyProgramObjectContext(ctx, streamID, data)
		if err != nil {
			bitfsdebug.Log("keymaster.cc-cli", "streamseed.index.program.rejected", func() any {
				return map[string]any{"path": mapping.path, "seedHashHex": mapping.seedHash, "code": streamprotocol.CodeOf(err)}
			})
			continue
		}
		if _, exists := programRecords[mapping.seedHash]; exists {
			continue
		}
		programRecords[mapping.seedHash] = streamProgramRecord{streamMapping: mapping, available: true}
		verifiedPrograms[mapping.seedHash] = verified
		bitfsdebug.Log("keymaster.cc-cli", "streamseed.index.program.verified", func() any {
			return map[string]any{"path": mapping.path, "seedHashHex": mapping.seedHash, "bytes": len(data)}
		})
	}

	verifiedNodes := make(map[string]streamNodeRecord)
	for _, mapping := range mappings {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, ok, err := readStreamCandidate(ctx, filepath.Join(c.Root, filepath.FromSlash(mapping.path)), mapping.size)
		if err != nil || !ok {
			continue
		}
		_, kind, err := streamwire.ReadVersionKind(data)
		if err != nil || (kind != streamprotocol.KindDataNode && kind != streamprotocol.KindEndNode) {
			continue
		}
		route, err := decodeStreamNodeRoute(data, kind)
		if err != nil {
			continue
		}
		verifiedProgram, ok := verifiedPrograms[route.programSeedHash]
		if !ok {
			continue
		}
		// mappings 可能来自同路径同长度替换前的缓存。先重新认证完整字节，再把
		// 已认证的 Seed Hash 交给 SDK 的语义验证入口，避免把旧身份套到新字节。
		freshHash, err := streamprotocol.MasterSeedHashContext(ctx, data)
		if err != nil {
			continue
		}
		expectedHash, err := streamprotocol.ParseDigestHex(mapping.seedHash)
		if err != nil || !freshHash.Equal(expectedHash) {
			continue
		}
		verified, err := node.VerifyNodeObjectWithSeedHash(data, expectedHash, route.nodeID, verifiedProgram)
		if err != nil {
			bitfsdebug.Log("keymaster.cc-cli", "streamseed.index.node.rejected", func() any {
				return map[string]any{"path": mapping.path, "programSeedHash": route.programSeedHash, "nodeId": strconv.FormatUint(uint64(route.nodeID), 10), "code": streamprotocol.CodeOf(err)}
			})
			continue
		}
		document := verified.Document()
		refsJSON, err := encodeStreamRefs(document.Refs)
		if err != nil {
			continue
		}
		record := streamNodeRecord{
			streamMapping:   mapping,
			programSeedHash: route.programSeedHash,
			nodeSeedHash:    mapping.seedHash,
			nodeID:          uint64(route.nodeID),
			kind:            uint64(verified.Kind()),
			refsJSON:        refsJSON,
			available:       true,
		}
		key := streamNodeKey(route.programSeedHash, record.nodeID, record.nodeSeedHash)
		if _, exists := verifiedNodes[key]; !exists {
			verifiedNodes[key] = record
		}
	}

	return c.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sell_stream_state WHERE root_id=?", c.rootID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sell_nodes WHERE root_id=?", c.rootID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sell_programs WHERE root_id=?", c.rootID); err != nil {
			return err
		}
		programHashes := make([]string, 0, len(programRecords))
		for hash := range programRecords {
			programHashes = append(programHashes, hash)
		}
		sort.Strings(programHashes)
		for _, hash := range programHashes {
			record := programRecords[hash]
			if _, err := tx.ExecContext(ctx, "INSERT INTO sell_programs(root_id,program_seed_hash,path,size,available) VALUES(?,?,?,?,1)", c.rootID, hash, record.path, record.size); err != nil {
				return err
			}
		}

		bySequence := make(map[string]map[uint64][]streamNodeRecord)
		for key, record := range priorConflicts {
			if _, exists := verifiedNodes[key]; !exists {
				// 已认证冲突是安全证据，不因后续刷新时某个文件缺失或失配而
				// 被抹除；缺失变体保持不可售，其余变体也无法绕过冲突。
				record.available = false
				verifiedNodes[key] = record
			}
		}
		for _, record := range verifiedNodes {
			if bySequence[record.programSeedHash] == nil {
				bySequence[record.programSeedHash] = make(map[uint64][]streamNodeRecord)
			}
			bySequence[record.programSeedHash][record.nodeID] = append(bySequence[record.programSeedHash][record.nodeID], record)
		}
		for programHash, sequences := range bySequence {
			for nodeID, records := range sequences {
				conflict := len(records) > 1
				for _, record := range records {
					if _, err := tx.ExecContext(ctx, "INSERT INTO sell_nodes(root_id,program_seed_hash,node_id,node_seed_hash,path,size,kind,refs_json,conflict,available) VALUES(?,?,?,?,?,?,?,?,?,?)",
						c.rootID, programHash, strconv.FormatUint(nodeID, 10), record.nodeSeedHash, record.path, record.size, record.kind, record.refsJSON, boolInt(conflict), boolInt(record.available)); err != nil {
						return err
					}
				}
				if conflict {
					bitfsdebug.Log("keymaster.cc-cli", "streamseed.index.sequence.conflict", func() any {
						return map[string]any{"programSeedHash": programHash, "nodeId": strconv.FormatUint(nodeID, 10), "authenticatedVariants": len(records)}
					})
				}
			}
			if err := rebuildStreamStateTx(ctx, tx, c.rootID, programHash); err != nil {
				return err
			}
		}
		return nil
	})
}

func (c *Catalog) loadPriorStreamConflicts(ctx context.Context) (map[string]streamNodeRecord, error) {
	rows, err := c.db.Readers.QueryContext(ctx, "SELECT program_seed_hash,node_id,node_seed_hash,path,size,kind,refs_json FROM sell_nodes WHERE root_id=? AND conflict=1", c.rootID)
	if err != nil {
		return nil, err
	}
	conflicts := make(map[string]streamNodeRecord)
	for rows.Next() {
		var record streamNodeRecord
		var idText string
		if err := rows.Scan(&record.programSeedHash, &idText, &record.nodeSeedHash, &record.path, &record.size, &record.kind, &record.refsJSON); err != nil {
			rows.Close()
			return nil, err
		}
		record.nodeID, err = strconv.ParseUint(idText, 10, 64)
		if err != nil {
			rows.Close()
			return nil, err
		}
		record.conflict = true
		record.available = false
		conflicts[streamNodeKey(record.programSeedHash, record.nodeID, record.nodeSeedHash)] = record
	}
	err = rows.Err()
	rows.Close()
	return conflicts, err
}

type streamNodeRoute struct {
	programSeedHash string
	nodeID          streamprotocol.NodeID
}

// decodeStreamNodeRoute 只从尚未认证的外壳定位目标节目和序号；最终认证始终由
// VerifyNodeObjectWithSeedHash 完成，这里不建立任何信任。
func decodeStreamNodeRoute(data []byte, kind streamprotocol.Kind) (streamNodeRoute, error) {
	var route streamNodeRoute
	var outer []cbor.RawMessage
	if err := cbor.Unmarshal(data, &outer); err != nil {
		return route, err
	}
	expected := 5
	if kind == streamprotocol.KindEndNode {
		expected = 4
	}
	if len(outer) != expected {
		return route, fmt.Errorf("node outer array length %d", len(outer))
	}
	var documentBytes []byte
	if err := cbor.Unmarshal(outer[2], &documentBytes); err != nil {
		return route, err
	}
	var document []cbor.RawMessage
	if err := cbor.Unmarshal(documentBytes, &document); err != nil {
		return route, err
	}
	if len(document) != streamprotocol.NodeDocumentArrayLength {
		return route, fmt.Errorf("node document array length %d", len(document))
	}
	var streamBytes []byte
	if err := cbor.Unmarshal(document[0], &streamBytes); err != nil {
		return route, err
	}
	streamID, err := streamprotocol.NewStreamID(streamBytes)
	if err != nil {
		return route, err
	}
	var nodeID uint64
	if err := cbor.Unmarshal(document[1], &nodeID); err != nil {
		return route, err
	}
	route.programSeedHash = streamID.Hex()
	route.nodeID = streamprotocol.NodeID(nodeID)
	return route, nil
}

func readStreamCandidate(ctx context.Context, path string, size uint64) ([]byte, bool, error) {
	if size == 0 || size > streamprotocol.MaxNodeObjectSize {
		return nil, false, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() || uint64(info.Size()) != size {
		return nil, false, nil
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(size)+1))
	if err != nil {
		return nil, false, err
	}
	if uint64(len(data)) != size {
		return nil, false, nil
	}
	current, err := file.Stat()
	if err != nil {
		return nil, false, err
	}
	if !current.Mode().IsRegular() || uint64(current.Size()) != size {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// Program 重读完整节目单并验证 MasterSeed 与 ProgramInfo 语义。若索引声称存在
// 连续 END 链，还逐个重读并验证链上节点，任何失败都会撤销对应派生可用性。
func (c *Catalog) Program(ctx context.Context, seedHash string) (*Program, *StreamState, error) {
	c.lifecycle.RLock()
	defer c.lifecycle.RUnlock()
	c.refreshMu.RLock()
	defer c.refreshMu.RUnlock()
	if c.closed {
		return nil, nil, errors.New("catalog: closed")
	}
	entry, verified, err := c.verifiedProgram(ctx, seedHash)
	if err != nil {
		return nil, nil, err
	}
	state, err := c.loadStreamState(ctx, seedHash)
	if err != nil {
		return nil, nil, err
	}
	if state.HasEnd && state.Contiguous {
		if err := c.verifyArchive(ctx, verified, seedHash); err != nil {
			return nil, nil, err
		}
		state, err = c.loadStreamState(ctx, seedHash)
		if err != nil {
			return nil, nil, err
		}
	}
	return &Program{Entry: entry}, &state, nil
}

// Node 重读目标节目和节点完整字节，重验 MasterSeed 与 StreamSeed 语义；只有
// END 请求在存在归档声明时才重验完整 END 链，部分链 DATA 仍可单独售卖。
// 普通 Preferred 路径不经过这里。
func (c *Catalog) Node(ctx context.Context, programSeedHash, nodeSeedHash string, nodeID uint64) (*Node, *StreamState, error) {
	c.lifecycle.RLock()
	defer c.lifecycle.RUnlock()
	c.refreshMu.RLock()
	defer c.refreshMu.RUnlock()
	if c.closed {
		return nil, nil, errors.New("catalog: closed")
	}
	_, verified, err := c.verifiedProgram(ctx, programSeedHash)
	if err != nil {
		return nil, nil, err
	}
	record, err := c.loadNodeRecord(ctx, programSeedHash, nodeID, nodeSeedHash)
	if err != nil {
		return nil, nil, err
	}
	entry, err := c.verifyNodeRecord(ctx, verified, record)
	if err != nil {
		return nil, nil, err
	}
	state, err := c.loadStreamState(ctx, programSeedHash)
	if err != nil {
		return nil, nil, err
	}
	if state.HasEnd && state.Contiguous && record.kind == uint64(streamprotocol.KindEndNode) {
		if err := c.verifyArchive(ctx, verified, programSeedHash); err != nil {
			return nil, nil, err
		}
		state, err = c.loadStreamState(ctx, programSeedHash)
		if err != nil {
			return nil, nil, err
		}
	}
	return &Node{Entry: entry, ProgramSeedHash: programSeedHash, NodeSeedHash: nodeSeedHash, NodeID: nodeID, Kind: record.kind, PreviousSeedHash: record.firstRefHash()}, &state, nil
}

func (c *Catalog) StreamNotifications(ctx context.Context, streamID string) ([]StreamNotification, error) {
	query := "SELECT program_seed_hash,latest_node_id,latest_node_seed_hash FROM sell_stream_state WHERE root_id=? AND conflict_count=0 AND latest_node_seed_hash<>''"
	args := []any{c.rootID}
	if streamID != "" {
		query += " AND program_seed_hash=?"
		args = append(args, streamID)
	}
	rows, err := c.db.Readers.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		streamID string
		nodeID   uint64
		seedHash string
	}
	var candidates []candidate
	for rows.Next() {
		var item candidate
		var idText string
		if err := rows.Scan(&item.streamID, &idText, &item.seedHash); err != nil {
			rows.Close()
			return nil, err
		}
		item.nodeID, err = strconv.ParseUint(idText, 10, 64)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	notifications := make([]StreamNotification, 0, len(candidates))
	for _, item := range candidates {
		_, verified, err := c.verifiedProgram(ctx, item.streamID)
		if err != nil {
			continue
		}
		if _, _, err := c.Node(ctx, item.streamID, item.seedHash, item.nodeID); err != nil {
			continue
		}
		notifications = append(notifications, StreamNotification{
			StreamID: item.streamID, NodeID: item.nodeID, NodeSeedHash: item.seedHash,
			ChannelPublisherKeyHex: verified.ChannelPublisherKey().Hex(),
		})
	}
	return notifications, nil
}

func (c *Catalog) verifiedProgram(ctx context.Context, seedHash string) (Entry, program.VerifiedProgram, error) {
	if _, err := streamprotocol.ParseDigestHex(seedHash); err != nil {
		return Entry{}, program.VerifiedProgram{}, ErrProgramNotFound
	}
	record, err := c.loadProgramRecord(ctx, seedHash)
	if err != nil {
		return Entry{}, program.VerifiedProgram{}, err
	}
	if !record.available {
		return Entry{}, program.VerifiedProgram{}, ErrProgramUnverified
	}
	path := filepath.Join(c.Root, filepath.FromSlash(record.path))
	data, ok, err := readStreamCandidate(ctx, path, record.size)
	if err != nil || !ok {
		_ = c.revokeProgram(ctx, seedHash, record.path)
		return Entry{}, program.VerifiedProgram{}, fmt.Errorf("%w: complete file is unavailable", ErrProgramUnverified)
	}
	streamID, _ := streamprotocol.ParseStreamIDHex(seedHash)
	verified, err := program.VerifyProgramObjectContext(ctx, streamID, data)
	if err != nil {
		_ = c.revokeProgram(ctx, seedHash, record.path)
		bitfsdebug.Log("keymaster.cc-cli", "streamseed.program.fresh_verification_failed", func() any {
			return map[string]any{"seedHashHex": seedHash, "path": record.path, "code": streamprotocol.CodeOf(err), "available": false}
		})
		return Entry{}, program.VerifiedProgram{}, fmt.Errorf("%w: %v", ErrProgramUnverified, err)
	}
	entry, err := c.mappingEntry(ctx, record.path, record.size, seedHash, record.blockCount)
	if err != nil {
		_ = c.revokeProgram(ctx, seedHash, record.path)
		return Entry{}, program.VerifiedProgram{}, fmt.Errorf("%w: mapping is unavailable", ErrProgramUnverified)
	}
	return entry, verified, nil
}

func (c *Catalog) verifyArchive(ctx context.Context, verified program.VerifiedProgram, programSeedHash string) error {
	rows, err := c.db.Readers.QueryContext(ctx, "SELECT n.path,n.size,m.seed_hash,m.blocks,n.node_id,n.node_seed_hash,n.kind,n.refs_json,n.conflict,n.available FROM sell_nodes n JOIN sell_mappings m ON m.root_id=n.root_id AND m.path=n.path WHERE n.root_id=? AND n.program_seed_hash=? AND n.available=1", c.rootID, programSeedHash)
	if err != nil {
		return err
	}
	records := make([]streamNodeRecord, 0)
	for rows.Next() {
		record := streamNodeRecord{programSeedHash: programSeedHash}
		var nodeID string
		if err := rows.Scan(&record.path, &record.size, &record.seedHash, &record.blockCount, &nodeID, &record.nodeSeedHash, &record.kind, &record.refsJSON, &record.conflict, &record.available); err != nil {
			rows.Close()
			return err
		}
		record.nodeID, err = strconv.ParseUint(nodeID, 10, 64)
		if err != nil {
			rows.Close()
			return err
		}
		records = append(records, record)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	sort.Slice(records, func(i, j int) bool { return records[i].nodeID < records[j].nodeID })
	state, conflicts := deriveStreamState(records)
	if len(conflicts) > 0 {
		return ErrSequenceConflict
	}
	if !state.HasEnd || !state.Contiguous {
		return ErrContentUnavailable
	}
	for _, record := range records {
		if record.conflict {
			return ErrSequenceConflict
		}
		if _, err := c.verifyNodeRecord(ctx, verified, record); err != nil {
			return err
		}
	}
	return nil
}

func (c *Catalog) verifyNodeRecord(ctx context.Context, verified program.VerifiedProgram, record streamNodeRecord) (Entry, error) {
	if record.conflict {
		return Entry{}, ErrSequenceConflict
	}
	if !record.available {
		return Entry{}, ErrContentUnavailable
	}
	path := filepath.Join(c.Root, filepath.FromSlash(record.path))
	data, ok, err := readStreamCandidate(ctx, path, record.size)
	if err != nil || !ok {
		_ = c.revokeNode(ctx, record)
		return Entry{}, fmt.Errorf("%w: complete file is unavailable", ErrContentUnavailable)
	}
	expectedHash, err := streamprotocol.ParseDigestHex(record.nodeSeedHash)
	if err != nil {
		_ = c.revokeNode(ctx, record)
		return Entry{}, fmt.Errorf("%w: invalid indexed seed hash", ErrContentUnavailable)
	}
	freshHash, err := streamprotocol.MasterSeedHashContext(ctx, data)
	if err != nil || !freshHash.Equal(expectedHash) {
		_ = c.revokeNode(ctx, record)
		bitfsdebug.Log("keymaster.cc-cli", "streamseed.node.fresh_verification_failed", func() any {
			return map[string]any{"programSeedHash": record.programSeedHash, "nodeId": strconv.FormatUint(record.nodeID, 10), "nodeSeedHash": record.nodeSeedHash, "path": record.path, "available": false}
		})
		return Entry{}, fmt.Errorf("%w: MasterSeed identity changed", ErrContentUnavailable)
	}
	if _, err := node.VerifyNodeObjectWithSeedHash(data, expectedHash, streamprotocol.NodeID(record.nodeID), verified); err != nil {
		_ = c.revokeNode(ctx, record)
		bitfsdebug.Log("keymaster.cc-cli", "streamseed.node.fresh_verification_failed", func() any {
			return map[string]any{"programSeedHash": record.programSeedHash, "nodeId": strconv.FormatUint(record.nodeID, 10), "nodeSeedHash": record.nodeSeedHash, "code": streamprotocol.CodeOf(err), "available": false}
		})
		return Entry{}, fmt.Errorf("%w: %v", ErrContentUnavailable, err)
	}
	entry, err := c.mappingEntry(ctx, record.path, record.size, record.nodeSeedHash, record.blockCount)
	if err != nil {
		_ = c.revokeNode(ctx, record)
		return Entry{}, fmt.Errorf("%w: mapping is unavailable", ErrContentUnavailable)
	}
	return entry, nil
}

func (c *Catalog) loadProgramRecord(ctx context.Context, seedHash string) (streamProgramRecord, error) {
	var record streamProgramRecord
	err := c.db.Readers.QueryRowContext(ctx, "SELECT p.path,p.size,m.seed_hash,m.blocks,p.available FROM sell_programs p JOIN sell_mappings m ON m.root_id=p.root_id AND m.path=p.path WHERE p.root_id=? AND p.program_seed_hash=?", c.rootID, seedHash).
		Scan(&record.path, &record.size, &record.seedHash, &record.blockCount, &record.available)
	if errors.Is(err, sql.ErrNoRows) {
		return record, ErrProgramNotFound
	}
	if err != nil {
		return record, err
	}
	return record, nil
}

func (c *Catalog) loadNodeRecord(ctx context.Context, programSeedHash string, nodeID uint64, nodeSeedHash string) (streamNodeRecord, error) {
	var record streamNodeRecord
	var idText string
	err := c.db.Readers.QueryRowContext(ctx, "SELECT n.path,n.size,m.seed_hash,m.blocks,n.node_id,n.node_seed_hash,n.kind,n.refs_json,n.conflict,n.available FROM sell_nodes n JOIN sell_mappings m ON m.root_id=n.root_id AND m.path=n.path WHERE n.root_id=? AND n.program_seed_hash=? AND n.node_id=? AND n.node_seed_hash=?",
		c.rootID, programSeedHash, strconv.FormatUint(nodeID, 10), nodeSeedHash).
		Scan(&record.path, &record.size, &record.seedHash, &record.blockCount, &idText, &record.nodeSeedHash, &record.kind, &record.refsJSON, &record.conflict, &record.available)
	if errors.Is(err, sql.ErrNoRows) {
		var conflicting int
		conflictErr := c.db.Readers.QueryRowContext(ctx, "SELECT COUNT(*) FROM sell_nodes WHERE root_id=? AND program_seed_hash=? AND node_id=? AND conflict=1", c.rootID, programSeedHash, strconv.FormatUint(nodeID, 10)).Scan(&conflicting)
		if conflictErr == nil && conflicting > 0 {
			return record, ErrSequenceConflict
		}
		return record, ErrNodeNotFound
	}
	if err != nil {
		return record, err
	}
	record.programSeedHash = programSeedHash
	record.nodeID = nodeID
	return record, nil
}

func (c *Catalog) mappingEntry(ctx context.Context, path string, size uint64, seedHash string, blocks uint64) (Entry, error) {
	entry := Entry{Path: filepath.Join(c.Root, filepath.FromSlash(path)), RelativePath: path, Name: filepath.Base(path), Size: size, SeedHashHex: seedHash, BlockCount: blocks, State: "ready"}
	c.faultsMu.RLock()
	fault := c.faults[path]
	c.faultsMu.RUnlock()
	if fault != "" {
		return Entry{}, ErrContentUnavailable
	}
	info, err := os.Lstat(entry.Path)
	if err != nil || !info.Mode().IsRegular() || uint64(info.Size()) != size {
		return Entry{}, ErrContentUnavailable
	}
	var seed []byte
	if err := c.db.Readers.QueryRowContext(ctx, "SELECT seed FROM sell_mappings WHERE root_id=? AND path=? AND size=? AND seed_hash=?", c.rootID, path, size, seedHash).Scan(&seed); err != nil {
		return Entry{}, err
	}
	entry.Seed = seed
	return entry, nil
}

func (c *Catalog) loadStreamState(ctx context.Context, programSeedHash string) (StreamState, error) {
	var state StreamState
	var hasEnd, contiguous int
	var conflictCount int
	var endNodeID, endNodeSeed, latestNodeID, latestNodeSeed string
	err := c.db.Readers.QueryRowContext(ctx, "SELECT has_end,end_node_id,end_node_seed_hash,contiguous,conflict_count,latest_node_id,latest_node_seed_hash FROM sell_stream_state WHERE root_id=? AND program_seed_hash=?", c.rootID, programSeedHash).
		Scan(&hasEnd, &endNodeID, &endNodeSeed, &contiguous, &conflictCount, &latestNodeID, &latestNodeSeed)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	state.HasEnd = hasEnd == 1
	state.Contiguous = contiguous == 1
	state.EndNodeSeed = endNodeSeed
	state.ConflictCount = conflictCount
	if latestNodeID != "" {
		state.LatestNodeID, err = strconv.ParseUint(latestNodeID, 10, 64)
		if err != nil {
			return StreamState{}, err
		}
		state.LatestNodeSeedHash = latestNodeSeed
	}
	if endNodeID != "" {
		state.EndNodeID, err = strconv.ParseUint(endNodeID, 10, 64)
		if err != nil {
			return StreamState{}, err
		}
	}
	return state, nil
}

func (c *Catalog) revokeProgram(ctx context.Context, seedHash, path string) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE sell_programs SET available=0 WHERE root_id=? AND program_seed_hash=? AND path=?", c.rootID, seedHash, path); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE sell_stream_state SET has_end=0,end_node_id=?,end_node_seed_hash=?,contiguous=0 WHERE root_id=? AND program_seed_hash=?", emptyStreamSeedHash, emptyStreamSeedHash, c.rootID, seedHash)
		return err
	})
}

func (c *Catalog) revokeNode(ctx context.Context, record streamNodeRecord) error {
	return c.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE sell_nodes SET available=0 WHERE root_id=? AND program_seed_hash=? AND node_id=? AND node_seed_hash=?", c.rootID, record.programSeedHash, strconv.FormatUint(record.nodeID, 10), record.nodeSeedHash); err != nil {
			return err
		}
		return rebuildStreamStateTx(ctx, tx, c.rootID, record.programSeedHash)
	})
}

func rebuildStreamStateTx(ctx context.Context, tx *sql.Tx, rootID, programSeedHash string) error {
	rows, err := tx.QueryContext(ctx, "SELECT node_id,node_seed_hash,kind,refs_json,conflict FROM sell_nodes WHERE root_id=? AND program_seed_hash=? AND available=1", rootID, programSeedHash)
	if err != nil {
		return err
	}
	records := make([]streamNodeRecord, 0)
	for rows.Next() {
		var record streamNodeRecord
		var idText string
		if err := rows.Scan(&idText, &record.nodeSeedHash, &record.kind, &record.refsJSON, &record.conflict); err != nil {
			rows.Close()
			return err
		}
		record.nodeID, err = strconv.ParseUint(idText, 10, 64)
		if err != nil {
			rows.Close()
			return err
		}
		records = append(records, record)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	state, refConflicts := deriveStreamState(records)
	for identity := range refConflicts {
		if _, err := tx.ExecContext(ctx, "UPDATE sell_nodes SET conflict=1 WHERE root_id=? AND program_seed_hash=? AND node_id=? AND node_seed_hash=?", rootID, programSeedHash, strconv.FormatUint(identity.nodeID, 10), identity.nodeSeedHash); err != nil {
			return err
		}
	}
	var persistedConflicts int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(DISTINCT node_id) FROM sell_nodes WHERE root_id=? AND program_seed_hash=? AND conflict=1", rootID, programSeedHash).Scan(&persistedConflicts); err != nil {
		return err
	}
	if persistedConflicts > state.ConflictCount {
		state.ConflictCount = persistedConflicts
	}
	if state.ConflictCount > 0 {
		state.HasEnd = false
		state.Contiguous = false
		state.EndNodeID = 0
		state.EndNodeSeed = emptyStreamSeedHash
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM sell_stream_state WHERE root_id=? AND program_seed_hash=?", rootID, programSeedHash); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO sell_stream_state(root_id,program_seed_hash,has_end,end_node_id,end_node_seed_hash,contiguous,conflict_count,latest_node_id,latest_node_seed_hash) VALUES(?,?,?,?,?,?,?,?,?)",
		rootID, programSeedHash, boolInt(state.HasEnd), strconv.FormatUint(state.EndNodeID, 10), state.EndNodeSeed, boolInt(state.Contiguous), state.ConflictCount,
		strconv.FormatUint(state.LatestNodeID, 10), state.LatestNodeSeedHash)
	return err
}

type streamNodeIdentity struct {
	programSeedHash string
	nodeID          uint64
	nodeSeedHash    string
}

type streamNodeRef struct {
	NodeID   uint64 `json:"node_id"`
	SeedHash string `json:"seed_hash"`
}

func deriveStreamState(records []streamNodeRecord) (StreamState, map[streamNodeIdentity]struct{}) {
	byID := make(map[uint64][]streamNodeRecord)
	ends := make([]streamNodeRecord, 0)
	refConflicts := make(map[streamNodeIdentity]struct{})
	parsedRefs := make(map[streamNodeIdentity][]streamNodeRef)
	for _, record := range records {
		identity := streamNodeIdentity{programSeedHash: record.programSeedHash, nodeID: record.nodeID, nodeSeedHash: record.nodeSeedHash}
		refs, err := decodeStreamRefs(record.refsJSON)
		if err != nil {
			refConflicts[identity] = struct{}{}
		} else {
			parsedRefs[identity] = refs
		}
		byID[record.nodeID] = append(byID[record.nodeID], record)
		if record.kind == uint64(streamprotocol.KindEndNode) {
			ends = append(ends, record)
		}
		if record.conflict {
			refConflicts[identity] = struct{}{}
		}
	}
	for nodeID, variants := range byID {
		if len(variants) > 1 {
			for _, variant := range variants {
				refConflicts[streamNodeIdentity{programSeedHash: variant.programSeedHash, nodeID: nodeID, nodeSeedHash: variant.nodeSeedHash}] = struct{}{}
			}
		}
	}
	// 额外引用也必须与已经接受的同序号节点一致；不能只检查第一条紧邻引用。
	for _, record := range records {
		identity := streamNodeIdentity{programSeedHash: record.programSeedHash, nodeID: record.nodeID, nodeSeedHash: record.nodeSeedHash}
		for _, ref := range parsedRefs[identity] {
			variants := byID[ref.NodeID]
			if len(variants) != 1 {
				continue
			}
			accepted := variants[0]
			if !strings.EqualFold(accepted.nodeSeedHash, ref.SeedHash) {
				refConflicts[identity] = struct{}{}
				refConflicts[streamNodeIdentity{programSeedHash: accepted.programSeedHash, nodeID: accepted.nodeID, nodeSeedHash: accepted.nodeSeedHash}] = struct{}{}
			}
		}
	}
	conflictedSequences := make(map[uint64]struct{})
	for identity := range refConflicts {
		conflictedSequences[identity.nodeID] = struct{}{}
	}
	state := StreamState{ConflictCount: len(conflictedSequences)}
	if len(refConflicts) == 0 {
		for nodeID, variants := range byID {
			if len(variants) != 1 || variants[0].conflict {
				continue
			}
			if state.LatestNodeSeedHash == "" || nodeID > state.LatestNodeID {
				state.LatestNodeID = nodeID
				state.LatestNodeSeedHash = variants[0].nodeSeedHash
			}
		}
	}
	if len(refConflicts) > 0 || len(ends) != 1 {
		return state, refConflicts
	}
	end := ends[0]
	maxID := uint64(0)
	for nodeID := range byID {
		if nodeID > maxID {
			maxID = nodeID
		}
	}
	if end.conflict || len(byID[end.nodeID]) != 1 || end.nodeID != maxID || end.nodeID >= uint64(len(byID)) {
		return state, refConflicts
	}
	previous := ""
	for nodeID := uint64(0); nodeID <= end.nodeID; nodeID++ {
		variants := byID[nodeID]
		if len(variants) != 1 || variants[0].conflict {
			return state, refConflicts
		}
		current := variants[0]
		identity := streamNodeIdentity{programSeedHash: current.programSeedHash, nodeID: current.nodeID, nodeSeedHash: current.nodeSeedHash}
		refs := parsedRefs[identity]
		if nodeID > 0 {
			if len(refs) == 0 || refs[0].NodeID != nodeID-1 || !strings.EqualFold(refs[0].SeedHash, previous) {
				return state, refConflicts
			}
		} else if len(refs) != 0 {
			return state, refConflicts
		}
		if nodeID < end.nodeID && current.kind != uint64(streamprotocol.KindDataNode) {
			return state, refConflicts
		}
		if nodeID == end.nodeID && current.kind != uint64(streamprotocol.KindEndNode) {
			return state, refConflicts
		}
		previous = current.nodeSeedHash
	}
	state.HasEnd = true
	state.Contiguous = true
	state.EndNodeID = end.nodeID
	state.EndNodeSeed = end.nodeSeedHash
	return state, refConflicts
}

func encodeStreamRefs(refs []node.NodeRef) (string, error) {
	value := make([]streamNodeRef, len(refs))
	for index, ref := range refs {
		value[index] = streamNodeRef{NodeID: uint64(ref.NodeID), SeedHash: ref.SeedHash.Hex()}
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func decodeStreamRefs(value string) ([]streamNodeRef, error) {
	if value == "" {
		return nil, fmt.Errorf("empty StreamSeed refs index")
	}
	var refs []streamNodeRef
	if err := json.Unmarshal([]byte(value), &refs); err != nil {
		return nil, err
	}
	if refs == nil || len(refs) > streamprotocol.MaxReferences {
		return nil, fmt.Errorf("invalid StreamSeed refs count")
	}
	for _, ref := range refs {
		if _, err := streamprotocol.ParseDigestHex(ref.SeedHash); err != nil {
			return nil, err
		}
	}
	return refs, nil
}

func (record streamNodeRecord) firstRefHash() string {
	refs, err := decodeStreamRefs(record.refsJSON)
	if err != nil || len(refs) == 0 {
		return ""
	}
	return refs[0].SeedHash
}

func streamNodeKey(programSeedHash string, nodeID uint64, nodeSeedHash string) string {
	return programSeedHash + ":" + strconv.FormatUint(nodeID, 10) + ":" + nodeSeedHash
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
