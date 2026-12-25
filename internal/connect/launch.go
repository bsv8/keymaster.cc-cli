package connect

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"sync"
	"time"
)

// LaunchToken 为钱包主动启动签发的一次性启动上下文。
// 令牌只在内存有效，不落盘：后台重启后运行代际变化，旧令牌自然失效。
// 令牌绑定已确认的目标 URL 推导的 origin、原钱包、来源、启动窗口与运行代际，
// 保留期限、单次消费及防重放；跨 origin 不能消费。
type LaunchToken struct {
	URL                     string
	ExpectedAppPublicKeyHex string
	RecordID                string
	BuiltinID               string
	Token                   string
	Origin                  string
	Network                 string
	WalletPublicKey         string
	Generation              string
	ExpiresAt               int64
}

// LaunchStore 持有未消费的一次性启动令牌。
type LaunchStore struct {
	mu      sync.Mutex
	records map[string]LaunchToken
}

func NewLaunchStore() *LaunchStore {
	return &LaunchStore{records: map[string]LaunchToken{}}
}

// LaunchTTL 为启动令牌有效期：钱包点击启动后 Demo 应立即自动 launch。
const LaunchTTL = 5 * time.Minute

// Issue 签发一次性令牌并顺带清理已过期记录。目标由后台按 App 记录解析：
// expectedPubkey 为期望公钥（未绑定内置为空），url 为可信入口，
// recordID/builtinID 记录行归属供绑定合并。
func (s *LaunchStore) Issue(origin, network, walletPub, generation string, ttl time.Duration, expectedPubkey, url, recordID, builtinID string) (LaunchToken, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return LaunchToken{}, err
	}
	now := time.Now()
	canonical, err := CanonicalOrigin(origin)
	if err != nil {
		return LaunchToken{}, err
	}
	rec := LaunchToken{
		Token:                   "launch_" + hex.EncodeToString(b),
		Origin:                  canonical,
		Network:                 network,
		WalletPublicKey:         walletPub,
		Generation:              generation,
		ExpiresAt:               now.Add(ttl).UnixMilli(),
		ExpectedAppPublicKeyHex: expectedPubkey,
		URL:                     url,
		RecordID:                recordID,
		BuiltinID:               builtinID,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for token, old := range s.records {
		if old.ExpiresAt <= now.UnixMilli() {
			delete(s.records, token)
		}
	}
	s.records[rec.Token] = rec
	return rec, nil
}

// InvalidateApp 使该公钥的全部未消费令牌失效（完整删除时调用）。
func (s *LaunchStore) InvalidateApp(appPublicKeyHex string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for token, rec := range s.records {
		if rec.ExpectedAppPublicKeyHex != "" && strings.EqualFold(rec.ExpectedAppPublicKeyHex, appPublicKeyHex) {
			delete(s.records, token)
			n++
		}
	}
	return n
}

// Consume 取出并删除令牌；调用方负责校验来源、过期与运行上下文。
// 先删除再校验：重放、错误来源与过期一律只生效一次。
func (s *LaunchStore) Consume(token string) (LaunchToken, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[token]
	if ok {
		delete(s.records, token)
	}
	return rec, ok
}
