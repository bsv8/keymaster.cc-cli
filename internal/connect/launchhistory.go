package connect

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bsv8/keymaster.cc-cli/apppublication"
)

// LaunchRecord 为钱包本地启动器记录：同网络/钱包/已验证 App 公钥一张卡。
// CurrentVersion 只取已成功使用过的最高签名版本（不拼接其他版本）；
// FloorVersion 为防降级下限，删除卡片后保留；渠道资料只保存当前版本。
type LaunchRecord struct {
	AppPublicKeyHex          string                    `json:"appPublicKeyHex"`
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
	Removed                  bool                      `json:"removed,omitempty"`
	// Pending 为待启动候选（交接前持久化，未提交不推进下限）。
	Pending *LaunchPending `json:"pending,omitempty"`
	// LastCommitInstanceId 去重：同一实例登录与入口提交只计一次。
	LastCommitInstanceId string `json:"lastCommitInstanceId,omitempty"`
}

func launchRecordKey(network, walletPublicKeyHex, appPublicKeyHex string) string {
	return strings.ToLower(network) + "|" + strings.ToLower(walletPublicKeyHex) + "|" + strings.ToLower(appPublicKeyHex)
}

// LaunchPending 为待启动候选引用。
type LaunchPending struct {
	ManifestSeedHashHex string `json:"manifestSeedHashHex"`
	Version             string `json:"version"`
	Channel             string `json:"channel"`
	At                  int64  `json:"at"`
}

// LaunchHistoryStore 持久保存启动记录（钱包根/connect/launch-history.json）。
type LaunchHistoryStore struct {
	mu      sync.Mutex
	path    string
	records map[string]LaunchRecord
}

func NewLaunchHistoryStore(protocolDir string) *LaunchHistoryStore {
	return &LaunchHistoryStore{path: filepath.Join(protocolDir, "launch-history.json"), records: map[string]LaunchRecord{}}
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
	for _, r := range list {
		if ApplicationKey(r.AppPublicKeyHex) == "" || (r.Network != "main" && r.Network != "test") || ApplicationKey(r.WalletPublicKeyHex) == "" {
			return fmt.Errorf("启动历史条目非法")
		}
		m[launchRecordKey(r.Network, r.WalletPublicKeyHex, r.AppPublicKeyHex)] = r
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
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].AppPublicKeyHex < list[j].AppPublicKeyHex })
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

func (s *LaunchHistoryStore) Get(network, walletPublicKeyHex, appPublicKeyHex string) (LaunchRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[launchRecordKey(network, walletPublicKeyHex, appPublicKeyHex)]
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

// RecordSuccess 合并一次真实启动成功：最高版本整份替换，同版本合并渠道。
func (s *LaunchHistoryStore) RecordSuccess(input LaunchRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := launchRecordKey(input.Network, input.WalletPublicKeyHex, input.AppPublicKeyHex)
	existing, had := s.records[key]
	next := input
	alreadyCounted := had && input.LastCommitInstanceId != "" && existing.LastCommitInstanceId == input.LastCommitInstanceId
	next.Pending = nil
	next.SuccessCount = 1
	if had && !existing.Removed {
		// 下限与同版本渠道合并对重复提交同样生效：幂等重提交不丢另一渠道资料，
		// 也不把已推进的下限改回本次版本。
		next.FloorVersion = existing.FloorVersion
		if existing.FloorVersion == "" || apppublication.CompareAppVersions(input.CurrentVersion, existing.FloorVersion) > 0 {
			next.FloorVersion = input.CurrentVersion
		}
		if !alreadyCounted {
			next.SuccessCount = existing.SuccessCount + 1
		}
		if existing.CurrentVersion != "" && apppublication.CompareAppVersions(input.CurrentVersion, existing.CurrentVersion) == 0 {
			// 同版本：保留另一渠道资料
			if input.URL == "" {
				next.URL = existing.URL
				next.URLDisplay = existing.URLDisplay
			}
			if input.FilesManifestSeedHashHex == "" {
				next.FilesManifestSeedHashHex = existing.FilesManifestSeedHashHex
				next.FilesDisplay = existing.FilesDisplay
				next.ManifestB64 = existing.ManifestB64
			}
		}
	} else if had && existing.Removed {
		// 移除后下限仍保留：新成功不得把下限降回本次版本之下。
		next.FloorVersion = existing.FloorVersion
		if existing.FloorVersion == "" || apppublication.CompareAppVersions(input.CurrentVersion, existing.FloorVersion) > 0 {
			next.FloorVersion = input.CurrentVersion
		}
	}
	if next.FloorVersion == "" {
		next.FloorVersion = next.CurrentVersion
	}
	if alreadyCounted && had {
		next.SuccessCount = existing.SuccessCount
	}
	if next.LastSuccessAt == 0 {
		next.LastSuccessAt = time.Now().UnixMilli()
	}
	prev, hadPrev := s.records[key]
	s.records[key] = next
	if err := s.saveLocked(); err != nil {
		if hadPrev {
			s.records[key] = prev
		} else {
			delete(s.records, key)
		}
		return err
	}
	_ = had
	return nil
}

// RemoveCard 从启动器移除卡片：清当前版本/渠道/频次，保留版本下限。
func (s *LaunchHistoryStore) RemoveCard(network, walletPublicKeyHex, appPublicKeyHex string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := launchRecordKey(network, walletPublicKeyHex, appPublicKeyHex)
	existing, ok := s.records[key]
	if !ok {
		return nil
	}
	next := LaunchRecord{
		AppPublicKeyHex:    strings.ToLower(appPublicKeyHex),
		Network:            network,
		WalletPublicKeyHex: strings.ToLower(walletPublicKeyHex),
		FloorVersion:       existing.FloorVersion,
		Removed:            true,
	}
	s.records[key] = next
	if err := s.saveLocked(); err != nil {
		s.records[key] = existing
		return err
	}
	return nil
}

// RecordPending 持久化待启动候选（保留既有下限/当前入口/频次）。
func (s *LaunchHistoryStore) RecordPending(rec LaunchRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := launchRecordKey(rec.Network, rec.WalletPublicKeyHex, rec.AppPublicKeyHex)
	existing, had := s.records[key]
	next := rec
	if had {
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
		next.Removed = existing.Removed
		next.LastCommitInstanceId = existing.LastCommitInstanceId
	}
	s.records[key] = next
	if err := s.saveLocked(); err != nil {
		if had {
			s.records[key] = existing
		} else {
			delete(s.records, key)
		}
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

// List 返回当前钱包/网络的可见卡片（按成功次数、最近成功时间排序）。
func (s *LaunchHistoryStore) List(network, walletPublicKeyHex string) []LaunchRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []LaunchRecord{}
	for _, r := range s.records {
		if r.Removed || r.CurrentVersion == "" || r.Network != network || !strings.EqualFold(r.WalletPublicKeyHex, walletPublicKeyHex) {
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
		return out[i].AppPublicKeyHex < out[j].AppPublicKeyHex
	})
	return out
}
