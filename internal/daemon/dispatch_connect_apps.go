package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/keymaster.cc-cli/internal/connect"
)

func (d *Daemon) opConnectPermissionsList(ctx context.Context, p kmapi.ConnectPermissionsListRequest) (any, *kmapi.ErrorDetail) {
	if d.connectMgr == nil {
		return nil, errDetail(kmapi.ErrInternal, "Connect 未就绪")
	}
	if isAppCaller(ctx) {
		return nil, errDetail(kmapi.ErrOriginRejected, "App 无权查询许可")
	}
	var out []map[string]any
	for _, e := range d.connectMgr.Permissions().Snapshot() {
		if p.ApplicationKey != nil && *p.ApplicationKey != "" && e.AppKey != *p.ApplicationKey {
			continue
		}
		out = append(out, map[string]any{
			"applicationKey": e.AppKey, "origin": e.Origin,
			"methods": append([]string{}, e.Methods...), "updatedAt": e.UpdatedAt,
		})
	}
	if out == nil {
		out = []map[string]any{}
	}
	return map[string]any{"permissions": out}, nil
}

func (d *Daemon) opConnectPermissionsRevoke(ctx context.Context, p kmapi.ConnectPermissionsRevokeRequest) (any, *kmapi.ErrorDetail) {
	if d.connectMgr == nil {
		return nil, errDetail(kmapi.ErrInternal, "Connect 未就绪")
	}
	if isAppCaller(ctx) {
		return nil, errDetail(kmapi.ErrOriginRejected, "App 无权撤销许可")
	}
	if strings.TrimSpace(p.ApplicationKey) == "" || strings.TrimSpace(p.Method) == "" {
		return nil, errDetail(kmapi.ErrBadRequest, "applicationKey/method 必填")
	}
	if !connect.IsApprovalMethod(p.Method) {
		return nil, errDetail(kmapi.ErrBadRequest, "操作不支持自动许可")
	}
	if perr := d.revokeAutoPermission(p.ApplicationKey, p.Method); perr != nil {
		return nil, perr
	}
	d.publishConnect()
	return kmapi.Ok{Ok: true}, nil
}

func (d *Daemon) opConnectHistoryList(ctx context.Context, p kmapi.ConnectHistoryListRequest) (any, *kmapi.ErrorDetail) {
	if d.connectMgr == nil {
		return nil, errDetail(kmapi.ErrInternal, "Connect 未就绪")
	}
	if isAppCaller(ctx) {
		return nil, errDetail(kmapi.ErrOriginRejected, "App 无权查询历史")
	}
	appKey := ""
	if p.ApplicationKey != nil {
		appKey = *p.ApplicationKey
	}
	limit := 200
	if p.Limit != nil && *p.Limit > 0 {
		limit = *p.Limit
		if limit > 1000 {
			limit = 1000
		}
	}
	kind := ""
	if p.Kind != nil {
		kind = *p.Kind
	}
	store := d.activityStore()
	switch kind {
	case "sessions":
		if store == nil {
			return nil, errDetail(kmapi.ErrInternal, "活动记录未就绪")
		}
		if connect.ApplicationKey(appKey) == "" {
			return nil, errDetail(kmapi.ErrBadRequest, "已验证 App 公钥必填")
		}
		cursor := ""
		if p.Cursor != nil {
			cursor = *p.Cursor
		}
		sessions, nextCursor, err := store.ListSessions(appKey, cursor, limit)
		if err != nil {
			return nil, errDetail(kmapi.ErrInternal, "活动记录读取失败")
		}
		out := make([]map[string]any, 0, len(sessions))
		for _, s := range sessions {
			m := map[string]any{
				"id": s.ID, "applicationKey": s.AppKey, "origin": s.Origin, "status": s.Status,
				"startedAt": s.StartedAt, "operationCount": s.OperationCount,
				"signCount": s.SignCount, "spendSats": s.SpendSats, "pendingSats": s.PendingSats,
			}
			if s.AppName != "" {
				m["appName"] = s.AppName
			}
			if s.Network != "" {
				m["network"] = s.Network
			}
			if s.BindingID != "" {
				m["bindingId"] = s.BindingID
			}
			if s.EndedAt != 0 {
				m["endedAt"] = s.EndedAt
			}
			if s.EndReason != "" {
				m["endReason"] = s.EndReason
			}
			out = append(out, m)
		}
		resp := map[string]any{"sessions": out}
		if nextCursor != "" {
			resp["nextCursor"] = nextCursor
		}
		return resp, nil
	case "operations":
		if store == nil {
			return nil, errDetail(kmapi.ErrInternal, "活动记录未就绪")
		}
		sessionID := ""
		if p.SessionID != nil {
			sessionID = *p.SessionID
		}
		if sessionID == "" {
			return nil, errDetail(kmapi.ErrBadRequest, "sessionId 必填")
		}
		session, ok := store.GetSession(sessionID)
		if !ok || (appKey != "" && session.AppKey != appKey) {
			return nil, errDetail(kmapi.ErrNotFound, "活动会话不存在")
		}
		cursor := ""
		if p.Cursor != nil {
			cursor = *p.Cursor
		}
		ops, nextCursor, err := store.ListOperations(sessionID, cursor, limit)
		if err != nil {
			return nil, errDetail(kmapi.ErrInternal, "活动记录读取失败")
		}
		out := make([]map[string]any, 0, len(ops))
		for _, op := range ops {
			out = append(out, activityOperationView(op, false))
		}
		resp := map[string]any{"operations": out}
		if nextCursor != "" {
			resp["nextCursor"] = nextCursor
		}
		return resp, nil
	case "operation":
		if store == nil {
			return nil, errDetail(kmapi.ErrInternal, "活动记录未就绪")
		}
		operationID := ""
		if p.OperationID != nil {
			operationID = *p.OperationID
		}
		if operationID == "" {
			return nil, errDetail(kmapi.ErrBadRequest, "operationId 必填")
		}
		op, ok := store.GetOperation(operationID)
		if !ok {
			return nil, errDetail(kmapi.ErrNotFound, "活动操作不存在")
		}
		if appKey != "" {
			session, sok := store.GetSession(op.SessionID)
			if !sok || session.AppKey != appKey {
				return nil, errDetail(kmapi.ErrNotFound, "活动操作不存在")
			}
		}
		return map[string]any{"operation": activityOperationView(op, true)}, nil
	}
	events := d.connectMgr.History().List(appKey, limit)
	out := make([]map[string]any, 0, len(events))
	for _, e := range events {
		out = append(out, map[string]any{
			"id": e.ID, "at": e.At, "applicationKey": e.AppKey, "origin": e.Origin,
			"kind":   e.Kind,
			"method": e.Method, "auto": e.Auto, "errorCode": e.ErrorCode, "detail": e.Detail,
		})
	}
	return map[string]any{"events": out}, nil
}

func activityOperationView(op connect.ActivityOperation, withMessages bool) map[string]any {
	m := map[string]any{
		"id": op.ID, "sessionId": op.SessionID, "kind": op.Kind,
		"receivedAt": op.ReceivedAt,
	}
	if op.RequestID != "" {
		m["requestId"] = op.RequestID
	}
	if op.Method != "" {
		m["method"] = op.Method
	}
	if op.FinishedAt != 0 {
		m["finishedAt"] = op.FinishedAt
	}
	if op.Outcome != "" {
		m["outcome"] = op.Outcome
	}
	if len(op.Facts) > 0 {
		m["facts"] = op.Facts
	}
	if op.ApprovalID != "" {
		m["approvalId"] = op.ApprovalID
	}
	if withMessages {
		if len(op.RequestMessage) > 0 {
			m["requestMessage"] = op.RequestMessage
		}
		if len(op.ResultMessage) > 0 {
			m["resultMessage"] = op.ResultMessage
		}
		if len(op.EventMessage) > 0 {
			m["eventMessage"] = op.EventMessage
		}
	}
	return m
}

func (d *Daemon) opConnectAppsList(ctx context.Context) (any, *kmapi.ErrorDetail) {
	if d.connectMgr == nil {
		return nil, errDetail(kmapi.ErrInternal, "Connect 未就绪")
	}
	if isAppCaller(ctx) {
		return nil, errDetail(kmapi.ErrOriginRejected, "App 无权查询应用")
	}
	// 应用目录只来自 App 表（当前钱包/网络）：身份与展示不再由授权/历史拼凑。
	// 许可与会话仍归各自模块管理，详情按公钥查询。身份不可用（锁定未解锁）
	// 时目录为空，在线连接与许可照常返回。
	var apps []map[string]any
	if network, walletPub, ierr := d.currentWalletIdentity(); ierr == nil {
		_ = d.ensureBuiltinApps(network, walletPub)
		authOrigin := map[string]string{}
		for _, a := range d.connectMgr.AuthStore().List() {
			key := connect.ApplicationKey(a.AppPublicKeyHex)
			if authOrigin[key] == "" {
				authOrigin[key] = a.Origin
			}
		}
		for _, r := range d.connectMgr.LaunchHistory().List(network, walletPub) {
			if r.AppPublicKeyHex == "" {
				continue
			}
			origin := authOrigin[r.AppPublicKeyHex]
			if entry := r.LaunchURL(); entry != "" {
				if _, entryOrigin, err := connect.CanonicalEntryURL(entry); err == nil {
					origin = entryOrigin
				}
			}
			item := map[string]any{"applicationKey": r.AppPublicKeyHex, "origin": origin}
			if name := launchDisplayName(r); name != "" {
				item["name"] = name
			}
			apps = append(apps, item)
		}
	}
	// 会话为应用下的在线连接实例（未关闭且未暂停），含创建时间与暂停标记。
	byID := map[string]connect.Auth{}
	for _, a := range d.connectMgr.AuthStore().List() {
		byID[a.AuthorizationID] = a
	}
	gen := d.connectMgr.Generation()
	connections := []map[string]any{}
	for _, c := range d.connectMgr.Connections().List() {
		if c.ClosedAt != 0 {
			continue
		}
		a, ok := byID[c.AuthID]
		if !ok || a.Generation == "" || a.Generation != gen {
			continue
		}
		key := connect.ApplicationKey(a.AppPublicKeyHex)
		connections = append(connections, map[string]any{
			"id": c.ID, "authId": c.AuthID, "applicationKey": key,
			"origin": a.Origin, "network": a.Network, "generation": a.Generation,
			"createdAt": c.CreatedAt, "lastSeen": c.LastSeen,
		})
	}
	perms := map[string][]string{}
	for _, e := range d.connectMgr.Permissions().Snapshot() {
		perms[e.AppKey] = append([]string{}, e.Methods...)
	}
	if apps == nil {
		apps = []map[string]any{}
	}
	if connections == nil {
		connections = []map[string]any{}
	}
	return map[string]any{
		"applications": apps, "connections": connections,
		"permissions": perms, "historyAvailable": true,
	}, nil
}

// opConnectConnectionPause 终结运行连接（保留长期应用许可）。
// 钱包管理上下文专用（钱包页面 teardown 时尽力调用）；已关闭幂等成功。
func (d *Daemon) opConnectConnectionPause(ctx context.Context, p kmapi.ConnectConnectionPauseRequest) (any, *kmapi.ErrorDetail) {
	if d.connectMgr == nil {
		return nil, errDetail(kmapi.ErrInternal, "Connect 未就绪")
	}
	if isAppCaller(ctx) {
		return nil, errDetail(kmapi.ErrOriginRejected, "App cannot end wallet-managed connections")
	}
	if strings.TrimSpace(p.AuthorizationID) == "" {
		return nil, errDetail(kmapi.ErrBadRequest, "authorizationId 必填")
	}
	a, ok := d.connectMgr.AuthStore().FindByID(p.AuthorizationID)
	if !ok {
		return nil, errDetail(kmapi.ErrNotFound, "授权不存在或已失效")
	}
	_ = a
	if d.connectMgr.Connections() != nil {
		d.connectMgr.Connections().Close(p.AuthorizationID)
	}
	if store := d.activityStore(); store != nil {
		_ = store.EndSessionsByAuthorization(p.AuthorizationID, "window-close", time.Now().UnixMilli())
	}
	d.publishConnect()
	return kmapi.Ok{Ok: true}, nil
}
