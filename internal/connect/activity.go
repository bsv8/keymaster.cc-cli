package connect

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	clidb "github.com/bsv8/keymaster.cc-cli/internal/database"
)

// ActivitySession 为永久活动会话（主表）：每个真实连接一条，ID 由钱包
// 生成，独立于运行时授权 ID。断开与撤权保留会话；完整删除 App 时
// 随 App 一并清除；钱包异常退出后遗留的未结束会话在下次启动时标记为中断。
type ActivitySession struct {
	ID              string `json:"id"`
	AppKey          string `json:"appKey,omitempty"`
	AppName         string `json:"appName,omitempty"`
	AppVersion      string `json:"appVersion,omitempty"`
	WalletPublicKey string `json:"walletPublicKey,omitempty"`
	Network         string `json:"network,omitempty"`
	Origin          string `json:"origin"`
	BindingID       string `json:"bindingId,omitempty"`
	AuthorizationID string `json:"authorizationId,omitempty"`
	StartedAt       int64  `json:"startedAt"`
	EndedAt         int64  `json:"endedAt,omitempty"`
	Status          string `json:"status"`
	EndReason       string `json:"endReason,omitempty"`
	OperationCount  int    `json:"operationCount"`
	SignCount       int    `json:"signCount"`
	SpendSats       string `json:"spendSats"`
	PendingSats     string `json:"pendingSats"`
}

// ActivityOperation 为永久活动操作（子表）：会话下的一次调用或事件。
// 只保存双向业务报文快照（不含 payload 正文）、钱包决定事实与结果。
type ActivityOperation struct {
	ID             string          `json:"id"`
	SessionID      string          `json:"sessionId"`
	Kind           string          `json:"kind"`
	RequestID      string          `json:"requestId,omitempty"`
	Method         string          `json:"method,omitempty"`
	ReceivedAt     int64           `json:"receivedAt"`
	FinishedAt     int64           `json:"finishedAt,omitempty"`
	RequestMessage json.RawMessage `json:"requestMessage,omitempty"`
	ResultMessage  json.RawMessage `json:"resultMessage,omitempty"`
	EventMessage   json.RawMessage `json:"eventMessage,omitempty"`
	Outcome        string          `json:"outcome,omitempty"`
	Facts          map[string]any  `json:"facts,omitempty"`
	ApprovalID     string          `json:"approvalId,omitempty"`
}

// ActivityStore 持久保存永久活动记录，位于统一物理数据库
// （wallet.sqlite）中的 connect_activity_* 表，物理连接归统一管理器。
type ActivityStore struct {
	mu     sync.Mutex
	shared *clidb.DB
	loaded bool
}

func NewActivityStore(shared *clidb.DB) *ActivityStore {
	return &ActivityStore{shared: shared}
}

func NewActivityID(prefix string) string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return prefix + "-" + strconv.FormatInt(0, 10)
	}
	return prefix + "-" + hex.EncodeToString(b)
}

var activitySchema = []string{
	`CREATE TABLE IF NOT EXISTS connect_activity_sessions(
		id TEXT PRIMARY KEY, app_key TEXT, app_name TEXT, app_version TEXT,
		wallet_public_key TEXT, network TEXT, origin TEXT NOT NULL,
		binding_id TEXT, authorization_id TEXT, started_at INTEGER NOT NULL,
		ended_at INTEGER, status TEXT NOT NULL, end_reason TEXT)`,
	`CREATE INDEX IF NOT EXISTS idx_connect_activity_sessions_app ON connect_activity_sessions(app_key, started_at, id)`,
	`CREATE INDEX IF NOT EXISTS idx_connect_activity_sessions_binding ON connect_activity_sessions(binding_id, started_at, id)`,
	`CREATE INDEX IF NOT EXISTS idx_connect_activity_sessions_auth ON connect_activity_sessions(authorization_id, started_at, id)`,
	`CREATE INDEX IF NOT EXISTS idx_connect_activity_sessions_status ON connect_activity_sessions(status, started_at, id)`,
	`CREATE TABLE IF NOT EXISTS connect_activity_operations(
		id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES connect_activity_sessions(id),
		request_id TEXT, kind TEXT NOT NULL, method TEXT,
		received_at INTEGER NOT NULL, finished_at INTEGER,
		spend_sats INTEGER NOT NULL DEFAULT 0, pending_sats INTEGER NOT NULL DEFAULT 0,
		signature_count INTEGER NOT NULL DEFAULT 0, approval_id TEXT,
		facts TEXT, request_message TEXT, result_message TEXT, event_message TEXT, outcome TEXT)`,
	`CREATE INDEX IF NOT EXISTS idx_connect_activity_operations_session ON connect_activity_operations(session_id, received_at, id)`,
	`CREATE INDEX IF NOT EXISTS idx_connect_activity_operations_approval ON connect_activity_operations(approval_id)`,
}

// Load 建表（统一库内前缀表），并将上一运行期遗留的未结束会话标记为中断。
func (s *ActivityStore) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

func (s *ActivityStore) loadLocked() error {
	if s.loaded {
		return nil
	}
	if s.shared == nil {
		return fmt.Errorf("activity: shared database required")
	}
	if err := s.shared.EnsureSchema(context.Background(), "connect_activity", 1, []string{"connect_activity_sessions", "connect_activity_operations"}, activitySchema); err != nil {
		return fmt.Errorf("activity schema: %w", err)
	}
	if _, err := s.shared.Writer.Exec(`UPDATE connect_activity_sessions SET status='interrupted', ended_at=?, end_reason='interrupted' WHERE status IN ('establishing','connected')`, time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("activity interrupt: %w", err)
	}
	s.loaded = true
	return nil
}

// readyLocked 返回统一写连接（单连接池串行写入），并确保 Schema 已加载。
func (s *ActivityStore) readyLocked() (*sql.DB, error) {
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s.shared.Writer, nil
}

// Close 不关闭共享数据库（由统一管理器持有）；保留以兼容调用方生命周期。
func (s *ActivityStore) Close() error { return nil }

func amountOf(facts map[string]any, key string) int64 {
	raw, ok := facts[key].(string)
	if !ok || raw == "" {
		return 0
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// signatureCountOf 计算已完成签名次数（每操作至多 1）：
// 成功的结果才计数；MAP 附签与 loginProof 为业务签名；
// 普通付款的 UTXO 输入签名不计。
func signatureCountOf(rec ActivityOperation) int64 {
	if rec.Outcome != "succeeded" {
		return 0
	}
	switch rec.Method {
	case "intent.sign", "identity.get", "application.sign_message", "application.sign_payment":
		return 1
	case "payment.pay":
		if rec.Facts != nil && rec.Facts["mapPublication"] == true {
			return 1
		}
	case "connect.login", "connect.launch":
		if rec.Facts != nil && rec.Facts["loginProof"] == true {
			return 1
		}
	}
	return 0
}

func factsJSON(facts map[string]any) (string, error) {
	if len(facts) == 0 {
		return "", nil
	}
	b, err := json.Marshal(facts)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func rawText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	return string(raw)
}

func nullText(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func nullInt(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

const sessionColumns = `id, app_key, app_name, app_version, wallet_public_key, network, origin, binding_id, authorization_id, started_at, ended_at, status, end_reason`

func scanSession(row interface{ Scan(...any) error }) (ActivitySession, error) {
	var rec ActivitySession
	var appKey, appName, appVersion, walletPub, network, bindingID, authID, endReason sql.NullString
	var endedAt sql.NullInt64
	err := row.Scan(&rec.ID, &appKey, &appName, &appVersion, &walletPub, &network, &rec.Origin, &bindingID, &authID, &rec.StartedAt, &endedAt, &rec.Status, &endReason)
	if err != nil {
		return rec, err
	}
	rec.AppKey, rec.AppName, rec.AppVersion = appKey.String, appName.String, appVersion.String
	rec.WalletPublicKey, rec.Network, rec.BindingID = walletPub.String, network.String, bindingID.String
	rec.AuthorizationID, rec.EndReason = authID.String, endReason.String
	if endedAt.Valid {
		rec.EndedAt = endedAt.Int64
	}
	return rec, nil
}

func (s *ActivityStore) CreateSession(rec ActivitySession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO connect_activity_sessions(id, app_key, app_name, app_version, wallet_public_key, network, origin, binding_id, authorization_id, started_at, ended_at, status, end_reason)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		rec.ID, nullText(rec.AppKey), nullText(rec.AppName), nullText(rec.AppVersion), nullText(rec.WalletPublicKey),
		nullText(rec.Network), rec.Origin, nullText(rec.BindingID), nullText(rec.AuthorizationID), rec.StartedAt,
		nullInt(rec.EndedAt), rec.Status, nullText(rec.EndReason))
	return err
}

// UpdateSession 以整记录覆盖写入（调用方先 Get 再合并回填字段）。
func (s *ActivityStore) UpdateSession(rec ActivitySession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO connect_activity_sessions(id, app_key, app_name, app_version, wallet_public_key, network, origin, binding_id, authorization_id, started_at, ended_at, status, end_reason)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET
		app_key=excluded.app_key, app_name=excluded.app_name, app_version=excluded.app_version,
		wallet_public_key=excluded.wallet_public_key, network=excluded.network, origin=excluded.origin,
		binding_id=excluded.binding_id, authorization_id=excluded.authorization_id,
		started_at=excluded.started_at, ended_at=excluded.ended_at, status=excluded.status, end_reason=excluded.end_reason`,
		rec.ID, nullText(rec.AppKey), nullText(rec.AppName), nullText(rec.AppVersion), nullText(rec.WalletPublicKey),
		nullText(rec.Network), rec.Origin, nullText(rec.BindingID), nullText(rec.AuthorizationID), rec.StartedAt,
		nullInt(rec.EndedAt), rec.Status, nullText(rec.EndReason))
	return err
}

func (s *ActivityStore) GetSession(id string) (ActivitySession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return ActivitySession{}, false
	}
	rec, err := scanSession(db.QueryRow(`SELECT `+sessionColumns+` FROM connect_activity_sessions WHERE id=?`, id))
	if err != nil {
		return ActivitySession{}, false
	}
	return rec, true
}

// OpenSessionByBinding 返回该绑定下仍打开的最新会话。
func (s *ActivityStore) OpenSessionByBinding(bindingID string) (ActivitySession, bool) {
	if bindingID == "" {
		return ActivitySession{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return ActivitySession{}, false
	}
	rec, err := scanSession(db.QueryRow(`SELECT `+sessionColumns+` FROM connect_activity_sessions
		WHERE binding_id=? AND status IN ('establishing','connected') ORDER BY started_at DESC, id DESC LIMIT 1`, bindingID))
	if err != nil {
		return ActivitySession{}, false
	}
	return rec, true
}

// SessionByBinding 返回该绑定下的最新会话（含已结束记录，供归属回填）。
func (s *ActivityStore) SessionByBinding(bindingID string) (ActivitySession, bool) {
	if bindingID == "" {
		return ActivitySession{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return ActivitySession{}, false
	}
	rec, err := scanSession(db.QueryRow(`SELECT `+sessionColumns+` FROM connect_activity_sessions
		WHERE binding_id=? ORDER BY CASE WHEN status IN ('establishing','connected') THEN 0 ELSE 1 END, started_at DESC, id DESC LIMIT 1`, bindingID))
	if err != nil {
		return ActivitySession{}, false
	}
	return rec, true
}

// OpenSessionByAuthorization 返回该授权下仍打开的最新会话。
func (s *ActivityStore) OpenSessionByAuthorization(authorizationID string) (ActivitySession, bool) {
	if authorizationID == "" {
		return ActivitySession{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return ActivitySession{}, false
	}
	rec, err := scanSession(db.QueryRow(`SELECT `+sessionColumns+` FROM connect_activity_sessions
		WHERE authorization_id=? AND status IN ('establishing','connected') ORDER BY started_at DESC, id DESC LIMIT 1`, authorizationID))
	if err != nil {
		return ActivitySession{}, false
	}
	return rec, true
}

// EndSessionsByAuthorization 结束该授权的打开会话（退出/暂停/断开）。
func (s *ActivityStore) EndSessionsByAuthorization(authorizationID, reason string, at int64) error {
	if authorizationID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return err
	}
	_, err = db.Exec(`UPDATE connect_activity_sessions SET status='ended', ended_at=?, end_reason=?
		WHERE authorization_id=? AND status IN ('establishing','connected')`, at, reason, authorizationID)
	return err
}

// DeleteByApp 删除该 App 在当前钱包/网络下的全部会话与操作（完整删除专用）。
// 未验证身份的会话 app_key 为空，不按来源猜测归属，保留不删。
func (s *ActivityStore) DeleteByApp(appKey, walletPublicKey, network string) error {
	if appKey == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return err
	}
	if _, err := db.Exec(`DELETE FROM connect_activity_operations WHERE session_id IN (
		SELECT id FROM connect_activity_sessions WHERE app_key=? AND wallet_public_key=? AND network=?)`,
		appKey, walletPublicKey, network); err != nil {
		return err
	}
	_, err = db.Exec(`DELETE FROM connect_activity_sessions WHERE app_key=? AND wallet_public_key=? AND network=?`,
		appKey, walletPublicKey, network)
	return err
}

// EndSessionsByApp 结束该 App 的全部打开会话（整 App 断开）。
func (s *ActivityStore) EndSessionsByApp(appKey, reason string, at int64) error {
	if appKey == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return err
	}
	_, err = db.Exec(`UPDATE connect_activity_sessions SET status='ended', ended_at=?, end_reason=?
		WHERE app_key=? AND status IN ('establishing','connected')`, at, reason, appKey)
	return err
}

func operationInsertArgs(rec ActivityOperation, facts string) []any {
	return []any{
		rec.ID, rec.SessionID, nullText(rec.RequestID), rec.Kind, nullText(rec.Method), rec.ReceivedAt,
		nullInt(rec.FinishedAt), amountOf(rec.Facts, "paymentTotalSats"), amountOf(rec.Facts, "paymentPendingSats"),
		signatureCountOf(rec), nullText(rec.ApprovalID), nullText(facts),
		nullText(rawText(rec.RequestMessage)), nullText(rawText(rec.ResultMessage)), nullText(rawText(rec.EventMessage)),
		nullText(rec.Outcome),
	}
}

const operationInsertSQL = `INSERT INTO connect_activity_operations(id, session_id, request_id, kind, method, received_at, finished_at, spend_sats, pending_sats, signature_count, approval_id, facts, request_message, result_message, event_message, outcome)
	VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

func (s *ActivityStore) CreateOperation(rec ActivityOperation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return err
	}
	facts, ferr := factsJSON(rec.Facts)
	if ferr != nil {
		return ferr
	}
	_, err = db.Exec(operationInsertSQL, operationInsertArgs(rec, facts)...)
	return err
}

// ModifyOperation 在同一把锁下读取并合并，避免回执与审批、付款统计相互覆盖。
// 回调返回 false 时不写库。回调内不能再调用仓储。
func (s *ActivityStore) ModifyOperation(id string, patch func(*ActivityOperation) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return err
	}
	rec, err := scanOperation(db.QueryRow("SELECT "+operationColumns+" FROM connect_activity_operations WHERE id=?", id), true)
	if err != nil {
		return err
	}
	if !patch(&rec) {
		return nil
	}
	facts, ferr := factsJSON(rec.Facts)
	if ferr != nil {
		return ferr
	}

	res, err := db.Exec(`UPDATE connect_activity_operations SET finished_at=?, spend_sats=?, pending_sats=?, signature_count=?, approval_id=?, facts=?, result_message=?, outcome=? WHERE id=?`,
		nullInt(rec.FinishedAt), amountOf(rec.Facts, "paymentTotalSats"), amountOf(rec.Facts, "paymentPendingSats"), signatureCountOf(rec), nullText(rec.ApprovalID), nullText(facts), nullText(rawText(rec.ResultMessage)), nullText(rec.Outcome), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("activity operation not found: %s", rec.ID)
	}
	return nil
}

const operationColumns = `id, session_id, request_id, kind, method, received_at, finished_at, approval_id, facts, request_message, result_message, event_message, outcome`

func scanOperation(row interface{ Scan(...any) error }, withMessages bool) (ActivityOperation, error) {
	var rec ActivityOperation
	var requestID, method, approvalID, facts, reqMsg, resMsg, evMsg, outcome sql.NullString
	var finishedAt sql.NullInt64
	err := row.Scan(&rec.ID, &rec.SessionID, &requestID, &rec.Kind, &method, &rec.ReceivedAt, &finishedAt, &approvalID, &facts, &reqMsg, &resMsg, &evMsg, &outcome)
	if err != nil {
		return rec, err
	}
	rec.RequestID, rec.Method, rec.ApprovalID = requestID.String, method.String, approvalID.String
	rec.Outcome = outcome.String
	if finishedAt.Valid {
		rec.FinishedAt = finishedAt.Int64
	}
	if withMessages {
		if reqMsg.Valid {
			rec.RequestMessage = json.RawMessage(reqMsg.String)
		}
		if resMsg.Valid {
			rec.ResultMessage = json.RawMessage(resMsg.String)
		}
		if evMsg.Valid {
			rec.EventMessage = json.RawMessage(evMsg.String)
		}
	}
	if facts.Valid && facts.String != "" {
		_ = json.Unmarshal([]byte(facts.String), &rec.Facts)
	}
	return rec, nil
}

func (s *ActivityStore) GetOperation(id string) (ActivityOperation, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return ActivityOperation{}, false
	}
	rec, err := scanOperation(db.QueryRow(`SELECT `+operationColumns+` FROM connect_activity_operations WHERE id=?`, id), true)
	if err != nil {
		return ActivityOperation{}, false
	}
	return rec, true
}

// OperationByApproval 返回与审批绑定的操作（审批决定/执行回填同一操作）。
func (s *ActivityStore) OperationByApproval(approvalID string) (ActivityOperation, bool) {
	if approvalID == "" {
		return ActivityOperation{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return ActivityOperation{}, false
	}
	rec, err := scanOperation(db.QueryRow(`SELECT `+operationColumns+` FROM connect_activity_operations WHERE approval_id=? ORDER BY received_at DESC, id DESC LIMIT 1`, approvalID), true)
	if err != nil {
		return ActivityOperation{}, false
	}
	return rec, true
}

func parseCursor(cursor string) (int64, string, bool) {
	if cursor == "" {
		return 0, "", false
	}
	atText, id, found := strings.Cut(cursor, "\n")
	if !found {
		return 0, "", false
	}
	at, err := strconv.ParseInt(atText, 10, 64)
	if err != nil {
		return 0, "", false
	}
	return at, id, true
}

// ListSessions 第一层：按 App 分页查询会话摘要（含操作数/已完成签名/支出聚合）。
func (s *ActivityStore) ListSessions(appKey, cursor string, limit int) ([]ActivitySession, string, error) {
	pageSize := limit
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 50 {
		pageSize = 50
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return nil, "", err
	}
	cursorAt, cursorID, hasCursor := parseCursor(cursor)
	var cursorAtArg any
	var cursorIDArg any
	if hasCursor {
		cursorAtArg = cursorAt
		cursorIDArg = cursorID
	}
	rows, err := db.Query(`SELECT `+sessionColumns+` FROM connect_activity_sessions
		WHERE app_key=? AND (? IS NULL OR started_at < ? OR (started_at=? AND id < ?))
		ORDER BY started_at DESC, id DESC LIMIT ?`, appKey, cursorAtArg, cursorAtArg, cursorAtArg, cursorIDArg, pageSize+1)
	if err != nil {
		return nil, "", err
	}
	var sessions []ActivitySession
	for rows.Next() {
		rec, serr := scanSession(rows)
		if serr != nil {
			_ = rows.Close()
			return nil, "", serr
		}
		sessions = append(sessions, rec)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	nextCursor := ""
	if len(sessions) > pageSize {
		last := sessions[pageSize-1]
		nextCursor = strconv.FormatInt(last.StartedAt, 10) + "\n" + last.ID
		sessions = sessions[:pageSize]
	}
	for i := range sessions {
		var n, signs, spend, pending int64
		row := db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(signature_count),0), COALESCE(SUM(spend_sats),0), COALESCE(SUM(pending_sats),0)
			FROM connect_activity_operations WHERE session_id=?`, sessions[i].ID)
		if serr := row.Scan(&n, &signs, &spend, &pending); serr == nil {
			sessions[i].OperationCount = int(n)
			sessions[i].SignCount = int(signs)
			sessions[i].SpendSats = strconv.FormatInt(spend, 10)
			sessions[i].PendingSats = strconv.FormatInt(pending, 10)
		}
		if sessions[i].SpendSats == "" {
			sessions[i].SpendSats = "0"
		}
		if sessions[i].PendingSats == "" {
			sessions[i].PendingSats = "0"
		}
	}
	return sessions, nextCursor, nil
}

// ListOperations 第二层：按会话分页查询操作摘要（SQL 只选摘要列，不读报文列）。
func (s *ActivityStore) ListOperations(sessionID, cursor string, limit int) ([]ActivityOperation, string, error) {
	pageSize := limit
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readyLocked()
	if err != nil {
		return nil, "", err
	}
	cursorAt, cursorID, hasCursor := parseCursor(cursor)
	var cursorAtArg any
	var cursorIDArg any
	if hasCursor {
		cursorAtArg = cursorAt
		cursorIDArg = cursorID
	}
	rows, err := db.Query(`SELECT id, session_id, request_id, kind, method, received_at, finished_at, approval_id, facts, NULL, NULL, NULL, outcome FROM connect_activity_operations
		WHERE session_id=? AND (? IS NULL OR received_at > ? OR (received_at=? AND id > ?))
		ORDER BY received_at ASC, id ASC LIMIT ?`, sessionID, cursorAtArg, cursorAtArg, cursorAtArg, cursorIDArg, pageSize+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var ops []ActivityOperation
	for rows.Next() {
		rec, serr := scanOperation(rows, false)
		if serr != nil {
			return nil, "", serr
		}
		ops = append(ops, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	nextCursor := ""
	if len(ops) > pageSize {
		last := ops[pageSize-1]
		nextCursor = strconv.FormatInt(last.ReceivedAt, 10) + "\n" + last.ID
		ops = ops[:pageSize]
	}
	return ops, nextCursor, nil
}
