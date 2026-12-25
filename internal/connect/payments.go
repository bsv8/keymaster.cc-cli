package connect

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// PaymentOutput 为业务输出：金额（聪，允许 0）与 locking script hex。
type PaymentOutput struct {
	Amount uint64 `json:"amount"`
	Script string `json:"script"`
}

// PaymentStatus 与 SDK ConnectPaymentStatus 对齐。
// pending/not_signed 为未提交；unknown 为结果未知；failed 为明确拒绝；
// accepted/already_known 为提交被接受（不代表区块确认）。
type PaymentStatus string

const (
	PaymentPending      PaymentStatus = "pending"
	PaymentNotSigned    PaymentStatus = "not_signed"
	PaymentUnknown      PaymentStatus = "unknown"
	PaymentFailed       PaymentStatus = "failed"
	PaymentAccepted     PaymentStatus = "accepted"
	PaymentAlreadyKnown PaymentStatus = "already_known"
)

// MapPublicationPlan 为钱包生成的 MAP v1 计划（原始协议分支 + 作者），
// 执行附签必须同时核对 OutputKind 与本计划，禁止由脚本内容反向推断授权。
type MapPublicationPlan struct {
	Type               string `json:"type"`
	Format             string `json:"format"`
	Content            string `json:"content"`
	Father             string `json:"father,omitempty"`
	AuthorPublicKeyHex string `json:"authorPublicKeyHex"`
}

// DomainRegistrationQuotePlan 为域名注册报价的钱包计划（业务字段 + 已配置可信公钥验签结论）。
type DomainRegistrationQuotePlan struct {
	Name                  string `json:"name"`
	Amount                uint64 `json:"amount"`
	StopHeight            uint64 `json:"stopHeight"`
	Years                 int    `json:"years"`
	BuyerPublicKeyHex     string `json:"buyerPublicKeyHex"`
	Signature             string `json:"signature"`
	Verified              bool   `json:"verified"`
	PublisherPublicKeyHex string `json:"publisherPublicKeyHex,omitempty"`
	PublisherAddress      string `json:"publisherAddress"`
}

// DomainOrderPlan 为域名订单付款标记计划（仅订单标识，不解释具体业务）。
type DomainOrderPlan struct {
	OrderID string `json:"orderId"`
}

// PaymentRecord 为持久幂等记录；RawHex 在批准后为已签名交易原文（先落盘再广播）。
// AuthorizationID/Generation 为创建时的原授权快照，
// 广播前必须复核原授权及运行代际，不能借新授权继续旧申请。
type PaymentRecord struct {
	AppPublicKeyHex   string `json:"appPublicKeyHex"`
	Key               string `json:"key"`
	PaymentID         string `json:"paymentId"`
	ClientRequestID   string `json:"clientRequestId"`
	Origin            string `json:"origin"`
	OwnerPublicKeyHex string `json:"ownerPublicKeyHex"`
	Network           string `json:"network"`
	AuthorizationID   string `json:"authorizationId,omitempty"`
	Generation        string `json:"generation,omitempty"`
	ApprovalID        string `json:"approvalId,omitempty"`
	// ActivityOperationID/ActivityTotalSats 为与原始付款活动操作的持久关联
	// （内部审计，不进入公开回执）；状态变化经变更回调同步派生统计。
	ActivityOperationID     string                       `json:"activityOperationId,omitempty"`
	ActivityTotalSats       string                       `json:"activityTotalSats,omitempty"`
	RequestDigest           string                       `json:"requestDigest"`
	OutputKind              string                       `json:"outputKind,omitempty"`
	ProtocolVersion         int                          `json:"protocolVersion,omitempty"`
	MapPublication          *MapPublicationPlan          `json:"mapPublication,omitempty"`
	DomainRegistrationQuote *DomainRegistrationQuotePlan `json:"domainRegistrationQuote,omitempty"`
	DomainOrder             *DomainOrderPlan             `json:"domainOrder,omitempty"`
	TemplateDigest          string                       `json:"templateDigest,omitempty"`
	Outputs                 []PaymentOutput              `json:"outputs"`
	Status                  PaymentStatus                `json:"status"`
	Txid                    string                       `json:"txid,omitempty"`
	FeeSats                 uint64                       `json:"feeSatoshis,omitempty"`
	ChangeSats              uint64                       `json:"changeSatoshis,omitempty"`
	Reason                  string                       `json:"reason,omitempty"`
	RawHex                  string                       `json:"rawHex,omitempty"`
	CreatedAt               int64                        `json:"createdAt"`
	UpdatedAt               int64                        `json:"updatedAt"`
}

// PaymentStore 持久保存付款记录（钱包根/connect/payments.json）。
type PaymentStore struct {
	mu    sync.Mutex
	path  string
	byKey map[string]PaymentRecord
	// OnMutated 在记录成功落盘后于锁外回调（deleted=true 表示记录已被删除）；
	// 守护进程用它同步原始付款活动操作的派生统计。
	OnMutated func(rec PaymentRecord, deleted bool)
}

func (s *PaymentStore) notify(rec PaymentRecord, deleted bool) {
	cb := s.OnMutated
	if cb != nil {
		cb(rec, deleted)
	}
}

// List 返回全部付款记录快照（启动校正扫描用）。
func (s *PaymentStore) List() []PaymentRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]PaymentRecord, 0, len(s.byKey))
	for _, r := range s.byKey {
		out = append(out, r)
	}
	return out
}

func NewPaymentStore(pluginDir string) *PaymentStore {
	return &PaymentStore{path: filepath.Join(pluginDir, "payments.json"), byKey: map[string]PaymentRecord{}}
}

// DeleteByApp 删除该 App 在当前钱包/网络下的全部付款记录（含已签名与
// 结果未知记录）。迟到条件写因记录不存在或 PaymentID 不符被拒（见
// PutIfUnchanged），新请求经 Claim 以新 PaymentID 重新创建。
// 返回删除条数。系统资金处理不读本存储，链上交易与 UTXO 不受影响。
func (s *PaymentStore) DeleteByApp(network, ownerPublicKeyHex, appPublicKeyHex string) (int, error) {
	s.mu.Lock()
	var deleted []PaymentRecord
	for key, r := range s.byKey {
		if r.Network == network && strings.EqualFold(r.OwnerPublicKeyHex, ownerPublicKeyHex) && strings.EqualFold(r.AppPublicKeyHex, appPublicKeyHex) {
			deleted = append(deleted, r)
			delete(s.byKey, key)
		}
	}
	if len(deleted) == 0 {
		s.mu.Unlock()
		return 0, nil
	}
	if err := s.saveLocked(); err != nil {
		// 回滚内存，等待用户重新点击删除重试。
		for _, r := range deleted {
			s.byKey[r.Key] = r
		}
		s.mu.Unlock()
		return 0, err
	}
	s.mu.Unlock()
	for _, r := range deleted {
		s.notify(r, true)
	}
	return len(deleted), nil
}

func (s *PaymentStore) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var list []PaymentRecord
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	m := map[string]PaymentRecord{}
	for _, r := range list {
		if r.Key == "" {
			continue
		}
		m[r.Key] = r
	}
	s.byKey = m
	return nil
}

func (s *PaymentStore) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	list := make([]PaymentRecord, 0, len(s.byKey))
	for _, r := range s.byKey {
		list = append(list, r)
	}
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

func (s *PaymentStore) Get(key string) (PaymentRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.byKey[key]
	return r, ok
}

// Delete 删除占位记录（冻结更新落盘失败等 synchronous 失败路径），以便重试可重新占位。
// 持久化失败时返回 error 并回滚内存，调用方按内部错误处理。
func (s *PaymentStore) Delete(key string) error {
	s.mu.Lock()
	prev, ok := s.byKey[key]
	if !ok {
		s.mu.Unlock()
		return nil
	}
	delete(s.byKey, key)
	if err := s.saveLocked(); err != nil {
		s.byKey[key] = prev
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()
	s.notify(prev, true)
	return nil
}

// DeleteIfUnchanged 条件删除：仅当当前记录与 base 的关键快照一致时才删除，
// 用于清理本流程创建的占位，避免误删后续状态。落盘失败回滚内存并返回 error。
func (s *PaymentStore) DeleteIfUnchanged(key string, base PaymentRecord) (ok bool, err error) {
	s.mu.Lock()
	cur, found := s.byKey[key]
	if !found {
		s.mu.Unlock()
		return true, nil
	}
	if cur.PaymentID != base.PaymentID || cur.Status != base.Status || cur.RequestDigest != base.RequestDigest || cur.RawHex != base.RawHex || cur.ApprovalID != base.ApprovalID {
		s.mu.Unlock()
		return false, nil
	}
	delete(s.byKey, key)
	if err := s.saveLocked(); err != nil {
		s.byKey[key] = cur
		s.mu.Unlock()
		return false, err
	}
	s.mu.Unlock()
	s.notify(cur, true)
	return true, nil
}

// PutIfUnchanged 条件更新：仅当当前记录与 base 的关键快照一致时才写入 next，
// 否则返回 ok=false 与当前记录，禁止旧快照覆盖后续状态。
// 比较维度：PaymentID、Status、RequestDigest、RawHex、ApprovalID——任一变化
// 都说明已有更新（审批决定、执行终态、重启收敛）先发生，本次写入必须放弃。
func (s *PaymentStore) PutIfUnchanged(key string, base, next PaymentRecord) (ok bool, cur PaymentRecord, err error) {
	s.mu.Lock()
	cur, found := s.byKey[key]
	if !found {
		s.mu.Unlock()
		return false, PaymentRecord{}, nil
	}
	if cur.PaymentID != base.PaymentID || cur.Status != base.Status || cur.RequestDigest != base.RequestDigest || cur.RawHex != base.RawHex || cur.ApprovalID != base.ApprovalID {
		s.mu.Unlock()
		return false, cur, nil
	}
	if next.Key == "" {
		s.mu.Unlock()
		return false, cur, fmt.Errorf("缺少 payment key")
	}
	now := time.Now().UnixMilli()
	if next.CreatedAt == 0 {
		next.CreatedAt = cur.CreatedAt
	}
	next.UpdatedAt = now
	s.byKey[key] = next
	if err := s.saveLocked(); err != nil {
		// 落盘失败必须恢复旧内存记录，否则内存与磁盘不一致：
		// 调用方看到 ok=false 会误以为是并发冲突而静默跳过收尾，
		// 冻结资金将在当前进程中持续冻结。
		s.byKey[key] = cur
		s.mu.Unlock()
		return false, cur, err
	}
	s.mu.Unlock()
	// 仅在成功落盘后同步活动统计；条件写冲突走上面的未写入路径，不触发。
	s.notify(next, false)
	return true, next, nil
}

// Claim 原子占住请求 ID：不存在时插入占位记录并返回 created=true；
// 已存在时返回现有记录，调用方不得覆盖。占位与限流检查在同一锁内完成，
// 并发相同 ID 不会重复选币、重复冻结或覆盖付款计划。
func (s *PaymentStore) Claim(r PaymentRecord, maxPending int) (created bool, existing PaymentRecord, err error) {
	s.mu.Lock()
	if r.Key == "" {
		s.mu.Unlock()
		return false, PaymentRecord{}, fmt.Errorf("缺少 payment key")
	}
	if cur, ok := s.byKey[r.Key]; ok {
		s.mu.Unlock()
		return false, cur, nil
	}
	if maxPending > 0 {
		n := 0
		for _, cur := range s.byKey {
			if cur.AppPublicKeyHex == r.AppPublicKeyHex && cur.OwnerPublicKeyHex == r.OwnerPublicKeyHex && cur.Network == r.Network {
				if cur.Status == PaymentPending || cur.Status == PaymentUnknown {
					n++
				}
			}
		}
		if n >= maxPending {
			s.mu.Unlock()
			return false, PaymentRecord{}, fmt.Errorf("payment-pending-limit")
		}
	}
	now := time.Now().UnixMilli()
	if r.CreatedAt == 0 {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	s.byKey[r.Key] = r
	if err := s.saveLocked(); err != nil {
		delete(s.byKey, r.Key)
		s.mu.Unlock()
		return false, PaymentRecord{}, err
	}
	s.mu.Unlock()
	s.notify(r, false)
	return true, r, nil
}

// ReconcileAfterRestart 收敛重启前遗留的未提交审批，避免永久 pending：
//   - pending 且无 RawHex（选币/冻结从未完成）：明确未提交，转 not_signed；
//   - pending、有 RawHex 但无 ApprovalID（冻结完成但审批从未创建）：从未广播，转 not_signed；
//   - pending、有 RawHex 且有 ApprovalID（审批存在过，批准与广播结果已不可考）：转 unknown，保留原申请查询能力。
//
// unknown/not_signed/failed/accepted/already_known 不动。
func (s *PaymentStore) ReconcileAfterRestart() error {
	s.mu.Lock()
	var changedRecords []PaymentRecord
	now := time.Now().UnixMilli()
	for key, r := range s.byKey {
		if r.Status != PaymentPending {
			continue
		}
		if r.RawHex == "" {
			r.Status = PaymentNotSigned
			r.Reason = "interrupted"
			r.UpdatedAt = now
			s.byKey[key] = r
			changedRecords = append(changedRecords, r)
			continue
		}
		if r.ApprovalID == "" {
			r.Status = PaymentNotSigned
			r.Reason = "interrupted"
			r.UpdatedAt = now
			s.byKey[key] = r
			changedRecords = append(changedRecords, r)
			continue
		}
		r.Status = PaymentUnknown
		if r.Reason == "" {
			r.Reason = "restart-interrupted"
		}
		r.UpdatedAt = now
		s.byKey[key] = r
		changedRecords = append(changedRecords, r)
	}
	if len(changedRecords) == 0 {
		s.mu.Unlock()
		return nil
	}
	err := s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	for _, r := range changedRecords {
		s.notify(r, false)
	}
	return nil
}

// CountPending 统计同身份下非终态记录数，用于限流。
func (s *PaymentStore) CountPending(appPublicKeyHex, owner, network string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.byKey {
		if r.AppPublicKeyHex == appPublicKeyHex && r.OwnerPublicKeyHex == owner && r.Network == network {
			if r.Status == PaymentPending || r.Status == PaymentUnknown {
				n++
			}
		}
	}
	return n
}

// PaymentIdentityKey 与 Web 钱包一致：网络、钱包、已验证 App 公钥。
func PaymentIdentityKey(network, appPublicKeyHex, owner string) string {
	raw, _ := json.Marshal([]any{"keymaster.connect-payment-id.v1", network, owner, appPublicKeyHex})
	return string(raw)
}

func PaymentRequestKey(identityKey, clientRequestID string) string {
	raw, _ := json.Marshal([]any{identityKey, clientRequestID})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
