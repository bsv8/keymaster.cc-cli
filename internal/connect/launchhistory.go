package connect

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bsv8/keymaster.cc-cli/apppublication"
)

// App 记录类型：系统内置与使用过的 App 共用同一张表。
const (
	LaunchTypeBuiltin = "builtin"
	LaunchTypeUsed    = "used"
)

// LaunchRecord 为钱包本地 App 表的一行：同网络/钱包内，内置标识与已验证
// App 公钥各自唯一；普通行必须有公钥，未绑定内置行可以没有。
// CurrentVersion 只取已成功使用过的最高签名版本（不拼接其他版本）；
// FloorVersion 为防降级下限，完整删除时随行清除；渠道资料只保存当前版本。
// ConfigName/ConfigURL 是内置配置入口，与已验证资料分开保存。
type LaunchRecord struct {
	ID                       string                    `json:"id"`
	Type                     string                    `json:"type"`
	BuiltinID                string                    `json:"builtinId,omitempty"`
	ConfigName               string                    `json:"configName,omitempty"`
	ConfigURL                string                    `json:"configUrl,omitempty"`
	AppPublicKeyHex          string                    `json:"appPublicKeyHex,omitempty"`
	Network                  string                    `json:"network"`
	WalletPublicKeyHex       string                    `json:"walletPublicKeyHex"`
	CurrentVersion           string                    `json:"currentVersion,omitempty"`
	FloorVersion             string                    `json:"floorVersion"`
	LastChannel              string                    `json:"lastChannel,omitempty"`
	URL                      string                    `json:"url,omitempty"`
	URLDisplay               apppublication.AppDisplay `json:"urlDisplay,omitempty"`
	FilesManifestSeedHashHex string                    `json:"filesManifestSeedHashHex,omitempty"`
	FilesDisplay             apppublication.AppDisplay `json:"filesDisplay,omitempty"`
	ManifestB64              string                    `json:"manifestB64,omitempty"`
	SuccessCount             int64                     `json:"successCount"`
	LastSuccessAt            int64                     `json:"lastSuccessAt"`
	// Removed 仅兼容旧 launch-history.json 读取：升级时 removed 行直接丢弃，不再写出。
	Removed bool `json:"removed,omitempty"`
	// Pending 为待启动候选（交接前持久化，未提交不推进下限）。
	Pending *LaunchPending `json:"pending,omitempty"`
	// LastCommitInstanceId 去重：同一实例登录与入口提交只计一次。
	LastCommitInstanceId string `json:"lastCommitInstanceId,omitempty"`
}

// LaunchURL 返回可启动的 URL 入口：优先已验证签名入口，未绑定内置行用配置入口。
func (r LaunchRecord) LaunchURL() string {
	if r.URL != "" {
		return r.URL
	}
	return r.ConfigURL
}

func UsedRecordID(appPublicKeyHex string) string {
	return "app:" + strings.ToLower(appPublicKeyHex)
}

func BuiltinRecordID(builtinID string) string {
	return "builtin:" + strings.TrimSpace(builtinID)
}

func launchRecordKey(network, walletPublicKeyHex, recordID string) string {
	return strings.ToLower(network) + "|" + strings.ToLower(walletPublicKeyHex) + "|" + recordID
}

func launchScopeKey(network, walletPublicKeyHex, appPublicKeyHex string) string {
	return strings.ToLower(network) + "|" + strings.ToLower(walletPublicKeyHex) + "|" + strings.ToLower(appPublicKeyHex)
}

var ErrAppDeleting = errors.New("应用正在删除")

// ErrBuiltinPubkeyConflict 内置行已绑定其他公钥时拒绝覆盖（不自动换绑）。
var ErrBuiltinPubkeyConflict = errors.New("builtin_pubkey_conflict: 内置应用已绑定其他公钥")

// LaunchPending 为待启动候选引用。
type LaunchPending struct {
	ManifestSeedHashHex string `json:"manifestSeedHashHex"`
	Version             string `json:"version"`
	Channel             string `json:"channel"`
	At                  int64  `json:"at"`
}

// BuiltinEntry 是按固定标识补齐内置行所需的配置入口。
type BuiltinEntry struct {
	ID   string
	Name string
	URL  string
}

// LaunchHistoryStore 持久保存 App 表（钱包根/connect/launch-history.json）。
type LaunchHistoryStore struct {
	mu      sync.Mutex
	path    string
	records map[string]LaunchRecord
	// deleting 为进程内删除守卫（作用域+公钥）：删除期间迟到的成功/候选写入拒绝。
	deleting map[string]bool
}

func NewLaunchHistoryStore(protocolDir string) *LaunchHistoryStore {
	return &LaunchHistoryStore{
		path:     filepath.Join(protocolDir, "launch-history.json"),
		records:  map[string]LaunchRecord{},
		deleting: map[string]bool{},
	}
}

func (s *LaunchHistoryStore) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var list []LaunchRecord
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("启动历史损坏: %v", err)
	}
	m := map[string]LaunchRecord{}
	for i := range list {
		r := &list[i]
		if r.Removed {
			// 旧 removed 行按新语义直接丢弃（下限不迁移）。
			continue
		}
		if (r.Network != "main" && r.Network != "test") || ApplicationKey(r.WalletPublicKeyHex) == "" {
			return fmt.Errorf("启动历史条目非法")
		}
		r.AppPublicKeyHex = strings.ToLower(r.AppPublicKeyHex)
		r.WalletPublicKeyHex = strings.ToLower(r.WalletPublicKeyHex)
		if r.Type == "" {
			r.Type = LaunchTypeUsed
		}
		if r.Type != LaunchTypeBuiltin && r.Type != LaunchTypeUsed {
			return fmt.Errorf("启动历史条目非法")
		}
		if r.Type == LaunchTypeBuiltin {
			if strings.TrimSpace(r.BuiltinID) == "" {
				return fmt.Errorf("启动历史条目非法")
			}
			if r.ID == "" {
				r.ID = BuiltinRecordID(r.BuiltinID)
			}
		} else if ApplicationKey(r.AppPublicKeyHex) == "" {
			return fmt.Errorf("启动历史条目非法")
		}
		if r.ID == "" {
			r.ID = UsedRecordID(r.AppPublicKeyHex)
		}
		key := launchRecordKey(r.Network, r.WalletPublicKeyHex, r.ID)
		if prev, dup := m[key]; dup {
			// 同标识重复仅保留下限更高的一份的下限，其余字段以后写为准。
			if prev.FloorVersion != "" && (r.FloorVersion == "" || apppublication.CompareAppVersions(prev.FloorVersion, r.FloorVersion) > 0) {
				r.FloorVersion = prev.FloorVersion
			}
		}
		m[key] = *r
	}
	s.records = m
	return nil
}

func (s *LaunchHistoryStore) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	list := make([]LaunchRecord, 0, len(s.records))
	for _, r := range s.records {
		r.Removed = false
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Network != list[j].Network {
			return list[i].Network < list[j].Network
		}
		if list[i].WalletPublicKeyHex != list[j].WalletPublicKeyHex {
			return list[i].WalletPublicKeyHex < list[j].WalletPublicKeyHex
		}
		return list[i].ID < list[j].ID
	})
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *LaunchHistoryStore) snapshotLocked() map[string]LaunchRecord {
	cp := make(map[string]LaunchRecord, len(s.records))
	for k, v := range s.records {
		cp[k] = v
	}
	return cp
}

func (s *LaunchHistoryStore) restoreLocked(cp map[string]LaunchRecord) {
	s.records = cp
}

// findByPubkeyLocked 在作用域内按已验证公钥查行（线性扫描，行数小）。
func (s *LaunchHistoryStore) findByPubkeyLocked(network, walletPublicKeyHex, appPublicKeyHex string) (LaunchRecord, string, bool) {
	for key, r := range s.records {
		if r.Network == network && strings.EqualFold(r.WalletPublicKeyHex, walletPublicKeyHex) && r.AppPublicKeyHex != "" && strings.EqualFold(r.AppPublicKeyHex, appPublicKeyHex) {
			return r, key, true
		}
	}
	return LaunchRecord{}, "", false
}

func (s *LaunchHistoryStore) findByBuiltinLocked(network, walletPublicKeyHex, builtinID string) (LaunchRecord, string, bool) {
	id := BuiltinRecordID(builtinID)
	key := launchRecordKey(network, walletPublicKeyHex, id)
	r, ok := s.records[key]
	return r, key, ok && r.Type == LaunchTypeBuiltin
}

// GetByID 按本地稳定标识在当前作用域查行。
func (s *LaunchHistoryStore) GetByID(network, walletPublicKeyHex, recordID string) (LaunchRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[launchRecordKey(network, walletPublicKeyHex, recordID)]
	return r, ok
}

// Get 按已验证公钥查行。
func (s *LaunchHistoryStore) Get(network, walletPublicKeyHex, appPublicKeyHex string) (LaunchRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, _, ok := s.findByPubkeyLocked(network, walletPublicKeyHex, appPublicKeyHex)
	return r, ok
}

// FloorViolated 判断版本是否低于本地下限；记录缺失时不违反。
func (s *LaunchHistoryStore) FloorViolated(network, walletPublicKeyHex, appPublicKeyHex, version string) bool {
	r, ok := s.Get(network, walletPublicKeyHex, appPublicKeyHex)
	if !ok || r.FloorVersion == "" {
		return false
	}
	return apppublication.CompareAppVersions(version, r.FloorVersion) < 0
}

// EnsureBuiltin 按固定标识在本地补齐或更新内置入口（配置与已验证资料分开）。
func (s *LaunchHistoryStore) EnsureBuiltin(network, walletPublicKeyHex string, entries []BuiltinEntry) error {
	if network != "main" && network != "test" {
		return fmt.Errorf("启动历史需要明确的钱包网络")
	}
	if ApplicationKey(walletPublicKeyHex) == "" {
		return fmt.Errorf("启动历史需要明确的钱包身份")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.snapshotLocked()
	changed := false
	for _, entry := range entries {
		if strings.TrimSpace(entry.ID) == "" {
			return fmt.Errorf("内置 App 标识不能为空")
		}
		key := launchRecordKey(network, walletPublicKeyHex, BuiltinRecordID(entry.ID))
		r, ok := s.records[key]
		if !ok {
			r = LaunchRecord{
				ID:                 BuiltinRecordID(entry.ID),
				Type:               LaunchTypeBuiltin,
				BuiltinID:          strings.TrimSpace(entry.ID),
				Network:            network,
				WalletPublicKeyHex: strings.ToLower(walletPublicKeyHex),
			}
			changed = true
		}
		if r.ConfigName != entry.Name || r.ConfigURL != entry.URL {
			r.ConfigName = entry.Name
			r.ConfigURL = entry.URL
			changed = true
		}
		s.records[key] = r
	}
	if !changed {
		return nil
	}
	if err := s.saveLocked(); err != nil {
		s.restoreLocked(prev)
		return err
	}
	return nil
}

// BeginDelete 登记删除守卫并返回是否此前已在删除中。
func (s *LaunchHistoryStore) BeginDelete(network, walletPublicKeyHex, appPublicKeyHex string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := launchScopeKey(network, walletPublicKeyHex, appPublicKeyHex)
	was := s.deleting[key]
	s.deleting[key] = true
	return was
}

func (s *LaunchHistoryStore) EndDelete(network, walletPublicKeyHex, appPublicKeyHex string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.deleting, launchScopeKey(network, walletPublicKeyHex, appPublicKeyHex))
}

func (s *LaunchHistoryStore) IsDeleting(network, walletPublicKeyHex, appPublicKeyHex string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleting[launchScopeKey(network, walletPublicKeyHex, appPublicKeyHex)]
}

func (s *LaunchHistoryStore) deletingLocked(network, walletPublicKeyHex, appPublicKeyHex string) bool {
	return s.deleting[launchScopeKey(network, walletPublicKeyHex, appPublicKeyHex)]
}

func maxVersion(values ...string) string {
	best := ""
	for _, v := range values {
		if v != "" && (best == "" || apppublication.CompareAppVersions(v, best) > 0) {
			best = v
		}
	}
	return best
}

// applySuccess 将一次成功合并进既有行（同版本合并渠道，高版本整份替换）。
func applySuccess(base LaunchRecord, input LaunchRecord, alreadyCounted bool) LaunchRecord {
	next := input
	next.ID = base.ID
	next.Type = base.Type
	next.BuiltinID = base.BuiltinID
	next.ConfigName = base.ConfigName
	next.ConfigURL = base.ConfigURL
	next.Pending = nil
	next.SuccessCount = base.SuccessCount + 1
	if alreadyCounted {
		next.SuccessCount = base.SuccessCount
	}
	next.FloorVersion = maxVersion(base.FloorVersion, input.CurrentVersion)
	if base.CurrentVersion != "" && apppublication.CompareAppVersions(input.CurrentVersion, base.CurrentVersion) == 0 {
		if input.URL == "" {
			next.URL = base.URL
			next.URLDisplay = base.URLDisplay
		}
		if input.FilesManifestSeedHashHex == "" {
			next.FilesManifestSeedHashHex = base.FilesManifestSeedHashHex
			next.FilesDisplay = base.FilesDisplay
			next.ManifestB64 = base.ManifestB64
		}
	}
	if next.LastSuccessAt == 0 {
		next.LastSuccessAt = base.LastSuccessAt
	}
	if next.LastSuccessAt == 0 {
		next.LastSuccessAt = time.Now().UnixMilli()
	}
	return next
}

// RecordSuccess 合并一次真实启动成功：最高版本整份替换，同版本合并渠道。
// input.BuiltinID 非空时做首次绑定合并：与既有同公钥行合并为内置行，
// 保留下限、合法入口、计数、授权归属（按公钥）与应用单引用。
func (s *LaunchHistoryStore) RecordSuccess(input LaunchRecord) error {
	if input.CurrentVersion == "" {
		return fmt.Errorf("启动成功缺少当前版本")
	}
	input.AppPublicKeyHex = strings.ToLower(input.AppPublicKeyHex)
	input.WalletPublicKeyHex = strings.ToLower(input.WalletPublicKeyHex)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deletingLocked(input.Network, input.WalletPublicKeyHex, input.AppPublicKeyHex) {
		return ErrAppDeleting
	}
	prev := s.snapshotLocked()
	pubRow, pubKey, hadPub := s.findByPubkeyLocked(input.Network, input.WalletPublicKeyHex, input.AppPublicKeyHex)
	var builtinRow LaunchRecord
	var builtinKey string
	hadBuiltin := false
	if input.BuiltinID != "" {
		builtinRow, builtinKey, hadBuiltin = s.findByBuiltinLocked(input.Network, input.WalletPublicKeyHex, input.BuiltinID)
	}
	// 绑定状态机在串行区末检：已绑定其他公钥的内置行拒绝覆盖（不自动换绑、不混用资料）。
	if hadBuiltin && builtinRow.AppPublicKeyHex != "" && !strings.EqualFold(builtinRow.AppPublicKeyHex, input.AppPublicKeyHex) {
		return ErrBuiltinPubkeyConflict
	}
	var next LaunchRecord
	switch {
	case hadPub && hadBuiltin && pubKey != builtinKey:
		// 首次绑定合并：内置行存续，吸收同公钥行资料并删除该行。
		alreadyCounted := (input.LastCommitInstanceId != "" && (pubRow.LastCommitInstanceId == input.LastCommitInstanceId || builtinRow.LastCommitInstanceId == input.LastCommitInstanceId))
		next = applySuccess(builtinRow, input, alreadyCounted)
		// 已有同公钥行版本更高时保留其完整资料，仅推进下限与最近渠道（不拼接版本）。
		if pubRow.CurrentVersion != "" && apppublication.CompareAppVersions(pubRow.CurrentVersion, next.CurrentVersion) > 0 {
			next.CurrentVersion = pubRow.CurrentVersion
			next.URL = pubRow.URL
			next.URLDisplay = pubRow.URLDisplay
			next.FilesManifestSeedHashHex = pubRow.FilesManifestSeedHashHex
			next.FilesDisplay = pubRow.FilesDisplay
			next.ManifestB64 = pubRow.ManifestB64
			next.LastChannel = pubRow.LastChannel
			if pubRow.LastSuccessAt > builtinRow.LastSuccessAt {
				next.LastSuccessAt = pubRow.LastSuccessAt
			}
		} else if pubRow.CurrentVersion != "" && next.CurrentVersion == pubRow.CurrentVersion {
			if next.URL == "" {
				next.URL = pubRow.URL
				next.URLDisplay = pubRow.URLDisplay
			}
			if next.FilesManifestSeedHashHex == "" {
				next.FilesManifestSeedHashHex = pubRow.FilesManifestSeedHashHex
				next.FilesDisplay = pubRow.FilesDisplay
				next.ManifestB64 = pubRow.ManifestB64
			}
		}
		next.FloorVersion = maxVersion(next.FloorVersion, pubRow.FloorVersion)
		total := pubRow.SuccessCount + builtinRow.SuccessCount
		if alreadyCounted {
			next.SuccessCount = total
		} else {
			next.SuccessCount = total + 1
		}
		delete(s.records, pubKey)
		s.records[builtinKey] = next
	case hadPub:
		alreadyCounted := input.LastCommitInstanceId != "" && pubRow.LastCommitInstanceId == input.LastCommitInstanceId
		next = applySuccess(pubRow, input, alreadyCounted)
		if next.SuccessCount == 0 {
			next.SuccessCount = pubRow.SuccessCount
		}
		s.records[pubKey] = next
	case hadBuiltin:
		alreadyCounted := input.LastCommitInstanceId != "" && builtinRow.LastCommitInstanceId == input.LastCommitInstanceId
		next = applySuccess(builtinRow, input, alreadyCounted)
		s.records[builtinKey] = next
	default:
		next = input
		next.ID = UsedRecordID(input.AppPublicKeyHex)
		next.Type = LaunchTypeUsed
		next.Pending = nil
		next.SuccessCount = 1
		next.FloorVersion = input.CurrentVersion
		if next.LastSuccessAt == 0 {
			next.LastSuccessAt = time.Now().UnixMilli()
		}
		s.records[launchRecordKey(input.Network, input.WalletPublicKeyHex, next.ID)] = next
	}
	if err := s.saveLocked(); err != nil {
		s.restoreLocked(prev)
		return err
	}
	return nil
}

// DeleteRow 删除一行（完整删除流程的最后一步）。未找到返回 false。
func (s *LaunchHistoryStore) DeleteRow(network, walletPublicKeyHex, recordID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := launchRecordKey(network, walletPublicKeyHex, recordID)
	if _, ok := s.records[key]; !ok {
		return false, nil
	}
	prev := s.snapshotLocked()
	delete(s.records, key)
	if err := s.saveLocked(); err != nil {
		s.restoreLocked(prev)
		return false, err
	}
	return true, nil
}

// RecordPending 持久化待启动候选（保留既有下限/当前入口/频次）。
func (s *LaunchHistoryStore) RecordPending(rec LaunchRecord) error {
	rec.AppPublicKeyHex = strings.ToLower(rec.AppPublicKeyHex)
	rec.WalletPublicKeyHex = strings.ToLower(rec.WalletPublicKeyHex)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deletingLocked(rec.Network, rec.WalletPublicKeyHex, rec.AppPublicKeyHex) {
		return ErrAppDeleting
	}
	prev := s.snapshotLocked()
	next := rec
	if existing, key, had := s.findByPubkeyLocked(rec.Network, rec.WalletPublicKeyHex, rec.AppPublicKeyHex); had {
		next.ID = existing.ID
		next.Type = existing.Type
		next.BuiltinID = existing.BuiltinID
		next.ConfigName = existing.ConfigName
		next.ConfigURL = existing.ConfigURL
		next.FloorVersion = existing.FloorVersion
		next.CurrentVersion = existing.CurrentVersion
		next.LastChannel = existing.LastChannel
		next.URL = existing.URL
		next.URLDisplay = existing.URLDisplay
		next.FilesManifestSeedHashHex = existing.FilesManifestSeedHashHex
		next.FilesDisplay = existing.FilesDisplay
		next.ManifestB64 = existing.ManifestB64
		next.SuccessCount = existing.SuccessCount
		next.LastSuccessAt = existing.LastSuccessAt
		next.LastCommitInstanceId = existing.LastCommitInstanceId
		s.records[key] = next
	} else {
		next.ID = UsedRecordID(rec.AppPublicKeyHex)
		next.Type = LaunchTypeUsed
		s.records[launchRecordKey(rec.Network, rec.WalletPublicKeyHex, next.ID)] = next
	}
	if err := s.saveLocked(); err != nil {
		s.restoreLocked(prev)
		return err
	}
	return nil
}

// FindByManifestSeedHash 按应用单 Seed Hash 找保存的完整原文记录（当前钱包/网络）。
func (s *LaunchHistoryStore) FindByManifestSeedHash(network, walletPublicKeyHex, seedHashHex string) (LaunchRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.records {
		if r.Network == network && strings.EqualFold(r.WalletPublicKeyHex, walletPublicKeyHex) && strings.EqualFold(r.FilesManifestSeedHashHex, seedHashHex) && r.ManifestB64 != "" {
			return r, true
		}
	}
	return LaunchRecord{}, false
}

// List 返回当前钱包/网络的可见行（内置行始终可见；使用过的行须已有成功版本），
// 按成功次数、最近成功时间、稳定标识排序。
func (s *LaunchHistoryStore) List(network, walletPublicKeyHex string) []LaunchRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []LaunchRecord{}
	for _, r := range s.records {
		if r.Network != network || !strings.EqualFold(r.WalletPublicKeyHex, walletPublicKeyHex) {
			continue
		}
		if r.Type != LaunchTypeBuiltin && r.CurrentVersion == "" {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SuccessCount != out[j].SuccessCount {
			return out[i].SuccessCount > out[j].SuccessCount
		}
		if out[i].LastSuccessAt != out[j].LastSuccessAt {
			return out[i].LastSuccessAt > out[j].LastSuccessAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}
