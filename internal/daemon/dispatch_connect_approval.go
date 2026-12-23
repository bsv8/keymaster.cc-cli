package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/keymaster.cc-cli/connectenvelope"
	"github.com/bsv8/keymaster.cc-cli/internal/connect"
)

// sweepExpiredApprovals 收敛过期审批：pending/approved未认领转为 cancelled，
// staged 直接清理；付款类释放确定未提交的冻结；清理附件引用防内存膨胀。
// 调用方在 list/decide/exec 入口调用，后台不依赖页面发送取消。
func (d *Daemon) sweepExpiredApprovals() {
	if d.connectMgr == nil {
		return
	}
	swept := d.connectMgr.Queue().SweepExpired(time.Now().UnixMilli())
	for _, a := range swept {
		if a.Method == "payment.pay" && (a.Status == "cancelled") {
			d.rejectPaymentByApproval(a, "timeout")
		}
		if a.Status == "cancelled" {
			appKey := connect.ApplicationKey(a.AppPublicKeyHex)
			_, _ = d.connectMgr.History().Append(connect.HistoryEvent{
				AppKey: appKey, Origin: a.Origin,
				Kind: "timed-out", Method: a.Method, Detail: a.ID,
			})
			d.finishActivityByApproval(a, "canceled", map[string]any{"errorCode": "timeout", "decision": "timed-out"})
		}
	}
	if len(swept) > 0 {
		d.publishConnect()
	}
}

// publishConnect 发布 Connect 状态变化（待办/连接/许可/历史）。
// 使用统一事件总线 connect 主题；慢消费者按现有背压重同步快照。
func (d *Daemon) publishConnect() {
	if d == nil || d.events == nil || d.connectMgr == nil {
		return
	}
	pending := 0
	for _, a := range d.connectMgr.Queue().List() {
		if a.Status == "pending" {
			pending++
		}
	}
	online := 0
	if d.connectMgr.Connections() != nil {
		online = len(d.connectMgr.Connections().Online())
	}
	d.events.Publish(kmapi.TopicConnect, "", nil, map[string]any{
		"pending": pending, "online": online,
	})
}

// connectSnapshot 返回 connect 主题快照态：待办、在线连接、许可与历史可用性。
func (d *Daemon) connectSnapshot() map[string]any {
	if d.connectMgr == nil {
		return map[string]any{"pending": 0, "online": 0, "historyAvailable": false}
	}
	d.sweepExpiredApprovals()
	pending := 0
	approvals := []map[string]any{}
	for _, a := range d.connectMgr.Queue().List() {
		if a.Status == "pending" {
			pending++
			approvals = append(approvals, a.View())
		}
	}
	online := 0
	if d.connectMgr.Connections() != nil {
		online = len(d.connectMgr.Connections().Online())
	}
	return map[string]any{
		"pending": pending, "online": online,
		"approvals":        approvals,
		"historyAvailable": true,
	}
}

// autoAllowed 为 CLI 授权策略（与浏览器钱包对齐）：
// identity/cipher 固定自动；intent 仅在永久开关开启且严格分类已知时自动；
// payment 永远人工（无不限额永久付款）。
func (d *Daemon) autoAllowed(auth connect.Auth, method string, snap map[string]any, attachments map[string][]byte) (bool, *kmapi.ErrorDetail) {
	switch method {
	case "identity.get", "cipher.encrypt", "cipher.decrypt":
		return true, nil
	case "intent.sign":
		if connect.ApplicationKey(auth.AppPublicKeyHex) == "" {
			return false, errDetail(kmapi.ErrBadRequest, "verified App identity required")
		}
		has, err := d.connectMgr.Permissions().Has(auth.AppPublicKeyHex, method)
		if err != nil {
			return false, errDetail(kmapi.ErrInternal, "许可读取失败")
		}
		if !has {
			return false, nil
		}
		contentType, _ := snap["contentType"].(string)
		classification := connectenvelope.ClassifyDomainIntent(contentType, attachments["content"], auth.Network, []string{auth.Origin})
		return classification.Kind == "known", nil
	default:
		return false, nil
	}
}

// grantAutoPermission 仅在批准时保存自动许可；拒绝/取消不保存。
// 写入失败返回 INTERNAL，调用方不得显示“已开启自动同意”。
// 许可与对应历史事件在 AppState 同一锁内一次落盘（原子提交）。
func (d *Daemon) grantAutoPermission(appKey, origin, method string) *kmapi.ErrorDetail {
	if method != "intent.sign" {
		return errDetail(kmapi.ErrBadRequest, "仅意图签名可开启永久签名")
	}
	err := d.connectMgr.AppState().GrantWithEvent(appKey, method, connect.HistoryEvent{
		AppKey: appKey, Origin: origin,
		Kind: "permission-granted", Method: method, Auto: true,
	})
	if err != nil {
		if err.Error() == "already granted" {
			return nil
		}
		return errDetail(kmapi.ErrInternal, "自动许可保存失败")
	}
	return nil
}

// revokeAutoPermission 取消单项自动许可；许可与历史事件在同一锁内一次落盘。
func (d *Daemon) revokeAutoPermission(appKey, method string) *kmapi.ErrorDetail {
	// 先查出归属用于历史（只读快照，不持有锁）。
	var origin string
	for _, e := range d.connectMgr.Permissions().Snapshot() {
		if e.AppKey == appKey {
			origin = e.Origin
			break
		}
	}
	if err := d.connectMgr.AppState().RevokeWithEvent(appKey, method, connect.HistoryEvent{
		AppKey: appKey, Origin: origin,
		Kind: "permission-revoked", Method: method,
	}); err != nil {
		return errDetail(kmapi.ErrInternal, "取消许可失败")
	}
	return nil
}

// recordApprovalHistory 记录审批决定与执行结果，区分人工/自动与业务失败。
// 同一决定同步回填永久活动操作（按审批 ID 关联，不另建记录）。
func (d *Daemon) recordApprovalHistory(a connect.Approval, kind string, auto bool, errCode string) {
	appKey := connect.ApplicationKey(a.AppPublicKeyHex)
	_, _ = d.connectMgr.History().Append(connect.HistoryEvent{
		AppKey: appKey, Origin: a.Origin,
		Kind: kind, Method: a.Method, Auto: auto, ErrorCode: errCode, Detail: a.ID,
	})
	facts := map[string]any{}
	if auto {
		facts["auto"] = true
	}
	if errCode != "" {
		facts["errorCode"] = errCode
	}
	switch kind {
	case "executed":
		if a.Method == "payment.pay" {
			for k, v := range d.paymentSpendFacts(a) {
				facts[k] = v
			}
		}
		d.finishActivityByApproval(a, "succeeded", facts)
	case "failed":
		d.finishActivityByApproval(a, "failed", facts)
	case "manual-approved":
		facts["decision"] = "manual-approved"
		d.finishActivityByApproval(a, "", facts)
	case "user-canceled":
		facts["decision"] = "canceled"
		if errCode == "user-rejected" {
			d.finishActivityByApproval(a, "rejected", facts)
		} else {
			d.finishActivityByApproval(a, "canceled", facts)
		}
	}
}

// validateBusinessParams 校验五类操作请求参数，生成不可被后续请求修改的快照。
// 返回深拷贝后的 params；调用方不得复用传入 map。
func validateBusinessParams(method string, params map[string]any) (map[string]any, *kmapi.ErrorDetail) {
	cp := deepCopyParams(params)
	switch method {
	case "identity.get":
		if err := checkIdentityParams(cp); err != nil {
			return nil, errDetail(kmapi.ErrBadRequest, err.Error())
		}
	case "intent.sign":
		if err := checkIntentParams(cp); err != nil {
			return nil, errDetail(kmapi.ErrBadRequest, err.Error())
		}
	case "cipher.encrypt":
		if err := checkCipherEncryptParams(cp); err != nil {
			return nil, errDetail(kmapi.ErrBadRequest, err.Error())
		}
	case "cipher.decrypt":
		if err := checkCipherDecryptParams(cp); err != nil {
			return nil, errDetail(kmapi.ErrBadRequest, err.Error())
		}
	case "payment.pay":
		// 付款参数由请求解析校验（脚本分支或 MAP 协议分支），此处仅检查存在性。
		if err := validatePaymentRequestParams(cp); err != nil {
			return nil, errDetail(kmapi.ErrBadRequest, err.Error())
		}
	case "msfile.import":
		if err := checkMsFileImportParams(cp); err != nil {
			return nil, errDetail(kmapi.ErrBadRequest, err.Error())
		}
	}
	return cp, nil
}

func deepCopyParams(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, vv := range t {
			out[k] = deepCopyValue(vv)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, vv := range t {
			out[i] = deepCopyValue(vv)
		}
		return out
	default:
		return v
	}
}

func checkIdentityParams(p map[string]any) error {
	return checkAudIatExpText(p, true)
}

func checkIntentParams(p map[string]any) error {
	if err := checkAudIatExpText(p, true); err != nil {
		return err
	}
	ct, _ := p["contentType"].(string)
	if strings.TrimSpace(ct) == "" {
		return errBad("contentType 必填")
	}
	return nil
}

func checkCipherEncryptParams(p map[string]any) error {
	ct, _ := p["contentType"].(string)
	if strings.TrimSpace(ct) == "" {
		return errBad("contentType 必填")
	}
	return nil
}

func checkCipherDecryptParams(p map[string]any) error {
	return nil
}

func checkMsFileImportParams(p map[string]any) error {
	fileName, _ := p["fileName"].(string)
	if strings.TrimSpace(fileName) == "" {
		return errBad("fileName 必填")
	}
	return nil
}

func checkAudIatExpText(p map[string]any, needText bool) error {
	aud, _ := p["aud"].(string)
	if strings.TrimSpace(aud) == "" {
		return errBad("aud 必填")
	}
	iat, ok1 := toInt64Any(p["iat"])
	exp, ok2 := toInt64Any(p["exp"])
	if !ok1 || !ok2 {
		return errBad("iat/exp 非法")
	}
	if exp <= iat {
		return errBad("exp 必须大于 iat")
	}
	if needText {
		t, _ := p["text"].(string)
		if strings.TrimSpace(t) == "" {
			return errBad("text 必填")
		}
	}
	return nil
}

func toInt64Any(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n != float64(int64(n)) {
			return 0, false
		}
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	case int32:
		return int64(n), true
	default:
		return 0, false
	}
}

type badErr string

func (e badErr) Error() string { return string(e) }
func errBad(s string) error    { return badErr(s) }

// withAuto 标记自动许可执行的上下文，用于历史区分人工/自动。
type autoKey string

const autoCallerKey autoKey = "km-auto"

func withAuto(ctx context.Context) context.Context {
	return context.WithValue(ctx, autoCallerKey, true)
}

func isAuto(ctx context.Context) bool {
	v, _ := ctx.Value(autoCallerKey).(bool)
	return v
}

// watchApprovalExpiry 为后台期限收敛：每 30s 扫描过期审批并终结、淘汰超期终态
// 缓存、收敛闲置/孤儿连接，不依赖页面发送取消通知。
// 关闭时随 lifecycle 退出；扫描本身幂等，重复调用不重复释放冻结。
func (d *Daemon) watchApprovalExpiry(lifecycle context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-lifecycle.Done():
			return
		case <-ticker.C:
			d.sweepExpiredApprovals()
			if d.connectMgr != nil && d.connectMgr.Queue() != nil {
				d.connectMgr.Queue().SweepTerminal(time.Now().UnixMilli())
			}
			d.sweepInvalidConnections()
		}
	}
}

// sweepInvalidConnections 关闭授权已消失或代际失效的运行连接。
func (d *Daemon) sweepInvalidConnections() {
	if d.connectMgr == nil || d.connectMgr.Connections() == nil {
		return
	}
	byID := map[string]connect.Auth{}
	for _, a := range d.connectMgr.AuthStore().List() {
		byID[a.AuthorizationID] = a
	}
	gen := d.connectMgr.Generation()
	changed := false
	for _, c := range d.connectMgr.Connections().List() {
		a, ok := byID[c.AuthID]
		if !ok || a.Generation == "" || a.Generation != gen {
			if d.connectMgr.Connections().Close(c.AuthID) {
				changed = true
			}
			continue
		}
	}
	if changed {
		d.publishConnect()
	}
}
