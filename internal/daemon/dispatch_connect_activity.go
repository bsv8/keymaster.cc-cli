package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/keymaster.cc-cli/internal/connect"
)

// 永久活动记录的 CLI 接入（会话主表 → 操作子表）：
//
//   - 请求先落盘：Web 宿主把 Receiver 的 messageSnapshot 作为
//     activityRequestMessage 附件随 connect.request.exec 提交；后台在
//     进入授权/执行前先创建操作记录，写入失败则停止执行。
//   - 结果回填：Web 宿主通过 Receiver onMessageSent 把实际发出的
//     结果/事件报文以 activityResultMessage 附件回传（exec 的内部
//     activity.result 方法仅供 Web 宿主使用，App 无法到达此分支）。
//   - 审批决定事实由 recordApprovalHistory 与过期收敛路径回填同一操作。

func isUUIDText(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	for i, c := range value {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func (d *Daemon) activityStore() *connect.ActivityStore {
	if d == nil || d.connectMgr == nil {
		return nil
	}
	return d.connectMgr.Activity()
}

func activityMessageFrom(attachments map[string][]byte, name string) json.RawMessage {
	raw, ok := attachments[name]
	if !ok || len(raw) == 0 {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	return json.RawMessage(append([]byte(nil), raw...))
}

// requiredActivityMessage 校验请求快照附件存在且为可解析的 JSON 对象。
// 登录/启动/业务调用统一在签发授权、签名或资金执行前调用；缺失即阻断。
func requiredActivityMessage(attachments map[string][]byte, requestID, method string) (json.RawMessage, error) {
	raw, ok := attachments["activityRequestMessage"]
	if !ok || len(raw) == 0 {
		return nil, fmt.Errorf("activity request snapshot missing")
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("activity request snapshot invalid: %w", err)
	}
	if requestID == "" || obj["type"] != "request" || obj["id"] != requestID || obj["method"] != method {
		return nil, fmt.Errorf("activity request snapshot mismatch")
	}
	return json.RawMessage(append([]byte(nil), raw...)), nil
}

func (d *Daemon) beginActivityOperation(session connect.ActivitySession, requestID, method string, attachments map[string][]byte) (connect.ActivityOperation, error) {
	store := d.activityStore()
	if store == nil {
		return connect.ActivityOperation{}, fmt.Errorf("activity store unavailable")
	}
	message, err := requiredActivityMessage(attachments, requestID, method)
	if err != nil {
		return connect.ActivityOperation{}, err
	}
	// 操作 ID 由可信 Web 宿主生成（crypto.randomUUID）随附件提交；
	// 后台强制格式校验，唯一性由主键约束保证（冲突即拒，不覆盖既有操作）。
	opID := strings.TrimSpace(string(attachments["activityOperationId"]))
	if !isUUIDText(opID) {
		return connect.ActivityOperation{}, fmt.Errorf("activity operation id invalid")
	}
	op := connect.ActivityOperation{
		ID: opID, SessionID: session.ID, Kind: "call",
		RequestID: requestID, Method: method, ReceivedAt: time.Now().UnixMilli(),
		RequestMessage: message,
	}
	if err := store.CreateOperation(op); err != nil {
		return connect.ActivityOperation{}, err
	}
	return op, nil
}

// markActivityLoginProof 标记操作实际生成了 loginProof（计入身份签名统计）。
func (d *Daemon) markActivityLoginProof(opID string) {
	store := d.activityStore()
	if store == nil || opID == "" {
		return
	}
	if err := store.ModifyOperation(opID, func(op *connect.ActivityOperation) bool {
		if op.Facts == nil {
			op.Facts = map[string]any{}
		}
		op.Facts["loginProof"] = true
		return true
	}); err != nil {
		traceActivityFailure("loginProof mark failed", err)
	}
}

func (d *Daemon) createActivitySession(session connect.ActivitySession) (connect.ActivitySession, error) {
	store := d.activityStore()
	if store == nil {
		return connect.ActivitySession{}, fmt.Errorf("activity store unavailable")
	}
	if session.ID == "" {
		session.ID = connect.NewActivityID("activity-session")
	}
	if session.StartedAt == 0 {
		session.StartedAt = time.Now().UnixMilli()
	}
	if session.Status == "" {
		session.Status = "establishing"
	}
	if err := store.CreateSession(session); err != nil {
		return connect.ActivitySession{}, err
	}
	return session, nil
}

// resolveCallActivitySession 按授权解析打开会话；无打开会话时以已验证授权新建已连接会话（锁定续行等）。
func (d *Daemon) resolveCallActivitySession(auth connect.Auth) (connect.ActivitySession, error) {
	store := d.activityStore()
	if store == nil {
		return connect.ActivitySession{}, fmt.Errorf("activity store unavailable")
	}
	if existing, ok := store.OpenSessionByAuthorization(auth.AuthorizationID); ok {
		return existing, nil
	}
	return d.createActivitySession(connect.ActivitySession{
		AppKey: connect.ApplicationKey(auth.AppPublicKeyHex), WalletPublicKey: auth.WalletPublicKey,
		Network: auth.Network, Origin: auth.Origin, AuthorizationID: auth.AuthorizationID,
		Status: "connected",
	})
}

func (d *Daemon) updateActivitySession(sessionID string, patch func(*connect.ActivitySession)) {
	store := d.activityStore()
	if store == nil || sessionID == "" {
		return
	}
	session, ok := store.GetSession(sessionID)
	if !ok {
		return
	}
	if session.Status == "ended" || session.Status == "failed" || session.Status == "interrupted" {
		return
	}
	patch(&session)
	if err := store.UpdateSession(session); err != nil {
		traceActivityFailure("session update failed", err)
	}
}

// finishActivityOperation 回填操作的结果状态与决定事实（不覆盖已回传的报文）。
func (d *Daemon) finishActivityOperation(op connect.ActivityOperation, outcome string, facts map[string]any) {
	store := d.activityStore()
	if store == nil || op.ID == "" {
		return
	}
	if err := store.ModifyOperation(op.ID, func(current *connect.ActivityOperation) bool {
		if len(facts) > 0 {
			if current.Facts == nil {
				current.Facts = map[string]any{}
			}
			// 支出与待核实金额互斥：状态变化时按最新事实改写，重复回填幂等删除旧口径。
			if _, has := facts["paymentTotalSats"]; has {
				delete(current.Facts, "paymentPendingSats")
			}
			if _, has := facts["paymentPendingSats"]; has {
				delete(current.Facts, "paymentTotalSats")
			}
			for k, v := range facts {
				current.Facts[k] = v
			}
		}
		if outcome != "" {
			current.Outcome = outcome
			current.FinishedAt = time.Now().UnixMilli()
		}
		return true
	}); err != nil {
		traceActivityFailure("operation finish failed", err)
	}
}

// finishActivityByApproval 按审批回填其操作；登录类审批的拒绝/失败同时收口会话。
func (d *Daemon) finishActivityByApproval(a connect.Approval, outcome string, facts map[string]any) {
	store := d.activityStore()
	if store == nil || a.ID == "" {
		return
	}
	op, ok := store.OperationByApproval(a.ID)
	if !ok {
		return
	}
	merged := map[string]any{"approvalId": a.ID}
	for k, v := range facts {
		merged[k] = v
	}
	d.finishActivityOperation(op, outcome, merged)
	if (op.Method == "connect.login" || op.Method == "connect.launch") &&
		(outcome == "failed" || outcome == "rejected" || outcome == "canceled") {
		reason, _ := merged["errorCode"].(string)
		if reason == "" {
			reason = outcome
		}
		now := time.Now().UnixMilli()
		d.updateActivitySession(op.SessionID, func(s *connect.ActivitySession) {
			s.Status = "failed"
			s.EndedAt = now
			s.EndReason = reason
		})
	}
}

// finishActivityStamp 回填操作终态（launch 的统一收口出口使用）。
func (d *Daemon) finishActivityStamp(op connect.ActivityOperation, outcome, errorCode string) {
	facts := map[string]any{}
	if errorCode != "" {
		facts["errorCode"] = errorCode
	}
	d.finishActivityOperation(op, outcome, facts)
}

func traceActivityFailure(what string, err error) {
	// 活动记录失败只留痕，不回滚已发生的业务（与钱包侧一致的结果未知策略由操作记录本身呈现）。
	fmt.Printf("[connect.activity] %s: %v\n", what, err)
}

// syncPaymentActivity 按付款记录的当前状态同步原活动操作的派生金额：
// 实际支出仅计已证明被接受的付款，广播未知单列待核实；只更新派生统计，
// 不改原始请求/响应报文，不退回已占用额度。重复同步幂等。
func (d *Daemon) syncPaymentActivity(rec connect.PaymentRecord) {
	store := d.activityStore()
	if store == nil || rec.ActivityOperationID == "" {
		return
	}
	if err := store.ModifyOperation(rec.ActivityOperationID, func(op *connect.ActivityOperation) bool {
		total := rec.ActivityTotalSats
		if total == "" {
			var sum uint64 = rec.FeeSats
			for _, out := range rec.Outputs {
				sum += out.Amount
			}
			total = fmt.Sprintf("%d", sum)
		}
		facts := map[string]any{}
		for k, v := range op.Facts {
			facts[k] = v
		}
		delete(facts, "paymentTotalSats")
		delete(facts, "paymentPendingSats")
		switch rec.Status {
		case connect.PaymentAccepted, connect.PaymentAlreadyKnown:
			facts["paymentTotalSats"] = total
		case connect.PaymentUnknown:
			facts["paymentPendingSats"] = total
		}
		if rec.MapPublication != nil {
			facts["mapPublication"] = true
		}
		if rec.Txid != "" {
			facts["txid"] = rec.Txid
		}
		op.Facts = facts
		return true
	}); err != nil {
		traceActivityFailure("payment activity sync failed", err)
	}
}

// syncPaymentActivityDeleted 删除付款记录后清除其活动派生金额（记录删除即无可证支出）。
func (d *Daemon) syncPaymentActivityDeleted(rec connect.PaymentRecord) {
	store := d.activityStore()
	if store == nil || rec.ActivityOperationID == "" {
		return
	}
	if err := store.ModifyOperation(rec.ActivityOperationID, func(op *connect.ActivityOperation) bool {
		if op.Facts == nil {
			return false
		}
		delete(op.Facts, "paymentTotalSats")
		delete(op.Facts, "paymentPendingSats")
		return true
	}); err != nil {
		traceActivityFailure("payment activity delete sync failed", err)
	}
}

// reconcilePaymentActivity 启动校正：付款记录已落盘而活动统计尚未更新
// （进程在两者之间异常退出）时，按当前付款状态补齐。仅处理有关联的记录。
func (d *Daemon) reconcilePaymentActivity() {
	if d.connectMgr == nil {
		return
	}
	for _, rec := range d.connectMgr.Payments().List() {
		if rec.ActivityOperationID != "" {
			d.syncPaymentActivity(rec)
		}
	}
}

// linkActivityApproval 把审批 ID 绑到先落盘的操作上，后续决定/执行按审批回填同一操作。
func (d *Daemon) linkActivityApproval(opID, approvalID string) {
	store := d.activityStore()
	if store == nil || opID == "" || approvalID == "" {
		return
	}
	if err := store.ModifyOperation(opID, func(op *connect.ActivityOperation) bool {
		op.ApprovalID = approvalID
		if op.Facts == nil {
			op.Facts = map[string]any{}
		}
		op.Facts["approvalId"] = approvalID
		return true
	}); err != nil {
		traceActivityFailure("approval link failed", err)
	}
}

// paymentSpendFacts 三口径分开：实际支出只计已证明被接受的付款
// （accepted/already_known）；广播未知（unknown）单列待核实金额；
// 未签名/失败/待处理均不计入。MAP 附签标记供签名计数。
func (d *Daemon) paymentSpendFacts(approval connect.Approval) map[string]any {
	keyRaw, _ := approval.Params["paymentKey"].(string)
	if keyRaw == "" || d.connectMgr == nil {
		return nil
	}
	rec, ok := d.connectMgr.Payments().Get(keyRaw)
	if !ok {
		return nil
	}
	var total uint64 = rec.FeeSats
	for _, out := range rec.Outputs {
		total += out.Amount
	}
	facts := map[string]any{"txid": rec.Txid}
	if rec.MapPublication != nil {
		facts["mapPublication"] = true
	}
	switch rec.Status {
	case connect.PaymentAccepted, connect.PaymentAlreadyKnown:
		facts["paymentTotalSats"] = fmt.Sprintf("%d", total)
	case connect.PaymentUnknown:
		facts["paymentPendingSats"] = fmt.Sprintf("%d", total)
	}
	return facts
}

// handleActivityResult 接收 Web 宿主回传的实际发出报文（结果/事件），回填同一操作/事件记录。
// 这是 Web↔Go 内部约定（method=activity.result），不属于 App 可见的 Connect 方法表。
func (d *Daemon) handleActivityResult(origin string, attachments map[string][]byte) (any, *kmapi.ErrorDetail) {
	store := d.activityStore()
	if store == nil {
		return nil, errDetail(kmapi.ErrInternal, "Connect 未就绪")
	}
	message := activityMessageFrom(attachments, "activityResultMessage")
	if len(message) == 0 {
		return map[string]any{"ok": true}, nil
	}
	var msg map[string]any
	if err := json.Unmarshal(message, &msg); err != nil {
		return map[string]any{"ok": true}, nil
	}
	now := time.Now().UnixMilli()
	if msg["type"] == "event" {
		bindingID, _ := msg["bindingId"].(string)
		session, ok := store.OpenSessionByBinding(bindingID)
		if !ok {
			return map[string]any{"ok": true}, nil
		}
		eventName, _ := msg["event"].(string)
		op := connect.ActivityOperation{
			ID: connect.NewActivityID("activity-op"), SessionID: session.ID, Kind: "event",
			Method: eventName, ReceivedAt: now, FinishedAt: now,
			EventMessage: message, Outcome: "succeeded",
		}
		if err := store.CreateOperation(op); err != nil {
			traceActivityFailure("event record failed", err)
		} else {
			d.publishConnect()
		}
		return map[string]any{"ok": true}, nil
	}
	// 结果回填必须携带宿主生成的永久操作 ID 并复核会话归属；
	// 禁止按请求 ID/时间/来源猜测（同源多窗口可重用相同请求 ID）。
	opID := strings.TrimSpace(string(attachments["activityOperationId"]))
	if opID == "" {
		traceActivityFailure("result report missing activityOperationId", fmt.Errorf("request id %v dropped", msg["id"]))
		return map[string]any{"ok": true}, nil
	}
	op, ok := store.GetOperation(opID)
	if !ok || msg["type"] != "result" || !isUUIDText(opID) || op.Kind != "call" || msg["id"] != op.RequestID {
		traceActivityFailure("unmatched activity result", fmt.Errorf("operation %s dropped", opID))
		return map[string]any{"ok": true}, nil
	}
	if session, found := store.GetSession(op.SessionID); !found || origin == "" || session.Origin != origin {
		traceActivityFailure("result origin mismatch", fmt.Errorf("operation %s dropped", opID))
		return map[string]any{"ok": true}, nil
	}
	outcome := "failed"
	errorCode := ""
	if okFlag, _ := msg["ok"].(bool); okFlag {
		outcome = "succeeded"
	} else if errObj, _ := msg["error"].(map[string]any); errObj != nil {
		errorCode, _ = errObj["code"].(string)
		switch {
		case errorCode == "user_rejected":
			outcome = "rejected"
		case strings.Contains(errorCode, "cancel"):
			outcome = "canceled"
		}
	}
	// 业务终态与实际发送的报文分别保存。取消审批时对外错误码也可能是 user_rejected。
	written := false
	err := store.ModifyOperation(opID, func(current *connect.ActivityOperation) bool {
		if len(current.ResultMessage) > 0 {
			if !bytes.Equal(current.ResultMessage, message) {
				traceActivityFailure("different duplicate result", fmt.Errorf("operation %s dropped", opID))
			}
			return false
		}
		current.ResultMessage = message
		if current.Outcome == "" {
			current.Outcome = outcome
		} else {
			outcome = current.Outcome
		}
		if current.FinishedAt == 0 {
			current.FinishedAt = now
		}
		if errorCode != "" {
			if current.Facts == nil {
				current.Facts = map[string]any{}
			}
			if _, exists := current.Facts["errorCode"]; !exists {
				current.Facts["errorCode"] = errorCode
			}
		}
		written = true
		return true
	})
	if err != nil {
		traceActivityFailure("result record failed", err)
	}
	if err != nil || !written {
		return map[string]any{"ok": true}, nil
	}
	// 建连/退出类结果同时驱动会话主表状态（绑定、连接、结束）。
	bindingID, _ := msg["bindingId"].(string)
	switch {
	case op.Method == "connect.login" || op.Method == "connect.launch":
		if outcome == "succeeded" {
			d.updateActivitySession(op.SessionID, func(s *connect.ActivitySession) {
				s.Status = "connected"
				if bindingID != "" {
					s.BindingID = bindingID
				}
			})
		} else {
			reason := errorCode
			if reason == "" {
				reason = outcome
			}
			d.updateActivitySession(op.SessionID, func(s *connect.ActivitySession) {
				s.Status = "failed"
				s.EndedAt = now
				s.EndReason = reason
			})
		}
	case op.Method == "connect.logout" && outcome == "succeeded":
		d.updateActivitySession(op.SessionID, func(s *connect.ActivitySession) {
			s.Status = "ended"
			s.EndedAt = now
			s.EndReason = "logout"
		})
	}
	d.publishConnect()
	return map[string]any{"ok": true}, nil
}
