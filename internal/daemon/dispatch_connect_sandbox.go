package daemon

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/bsv8/AppManifestProtocol/go/appmanifest"
	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/keymaster.cc-cli/apppublication"
	"github.com/bsv8/keymaster.cc-cli/internal/connect"
	"github.com/bsv8/keymaster.cc-cli/internal/servicecatalog"
)

// downloadDeploymentFile 复用普通任务的调度、资金控制和事件，不增加下载协议。
// 沙箱启动资源与应用单本身都按哈希经此取得：本地任务优先，缺失时走
// 既有 BitFS 买方调度；无卖家时任务失败并明确报错。
func (d *Daemon) downloadDeploymentFile(ctx context.Context, seed string) ([]byte, error) {
	if _, _, err := d.ensureTask(ctx, seed); err != nil {
		return nil, err
	}
	updates := make(chan Task, 1)
	d.tasks.mu.Lock()
	task := d.tasks.tasks[seed]
	if task == nil {
		d.tasks.mu.Unlock()
		return nil, fmt.Errorf("download task missing")
	}
	if task.subs == nil {
		task.subs = map[chan Task]struct{}{}
	}
	task.subs[updates] = struct{}{}
	snapshot := *task
	done := task.done
	d.tasks.mu.Unlock()
	defer func() { d.tasks.mu.Lock(); delete(task.subs, updates); d.tasks.mu.Unlock() }()
	for {
		switch snapshot.State {
		case TaskDone:
			stat, err := os.Lstat(snapshot.FinalPath)
			if err != nil {
				return nil, err
			}
			if !stat.Mode().IsRegular() {
				return nil, fmt.Errorf("download result is not a regular file")
			}
			return os.ReadFile(snapshot.FinalPath)
		case TaskFailed, TaskCancelled:
			return nil, fmt.Errorf("download failed: %s", snapshot.Error)
		}
		select {
		case snapshot = <-updates:
		case <-done:
			d.tasks.mu.Lock()
			snapshot = *task
			d.tasks.mu.Unlock()
			done = nil
		case <-ctx.Done():
			return nil, fmt.Errorf("deployment download did not complete: %w", ctx.Err())
		}
	}
}

// sandboxInstance 为一次 Files 沙箱运行的宿主侧实例：身份只来自已验证
// 应用单，文件在执行前全部获取并校验后缓存于实例内。
type sandboxInstance struct {
	ownerID   string // 持有该沙箱的工作区 WebSocket
	handedOff bool   // 同一实例仅首次接管获得引导令牌
	id        string
	token     string
	appHex    string
	aud       string
	raw       []byte
	m         *appmanifest.Manifest
	seed      string
	files     map[string][]byte
	active    bool
	// ready 表示取件校验完成（可供接管）；settled 表示准备已终结（成功 ready 或失败 err）。
	ready   bool
	settled bool
	err     error
	done    chan struct{}
	// runDone 在实例进入运行（finish 成功）或被中止时关闭；runErr 记录中止原因。
	runDone    chan struct{}
	runSettled bool
	runErr     error
	expiresAt  int64
}

const sandboxMaxBundleBytes = 128 << 20
const sandboxChunkBytes = 256 << 10

func (d *Daemon) sandboxAccess(ctx context.Context) *kmapi.ErrorDetail {
	if isAppCaller(ctx) {
		return errDetail(kmapi.ErrOriginRejected, "App cannot manage sandbox instances")
	}
	if err := d.needInit(); err != nil {
		return err
	}
	if err := d.needRunning(); err != nil {
		return err
	}
	return d.needUnlocked()
}

func (d *Daemon) currentWalletIdentity() (network, walletPub string, err error) {
	info, _, serr := d.store.Snapshot()
	if serr != nil {
		return "", "", serr
	}
	d.mu.Lock()
	walletPub = d.publicKey
	d.mu.Unlock()
	if walletPub == "" {
		return "", "", fmt.Errorf("wallet identity unavailable")
	}
	return info.BsvNetwork, walletPub, nil
}

func (d *Daemon) fetchSandboxFile(ctx context.Context, seedHashHex string) ([]byte, error) {
	return d.downloadDeploymentFile(ctx, seedHashHex)
}

// prepareSandbox 验证应用单、执行版本下限、原子认领实例并完整获取校验
// 全部启动资源；已运行/准备中实例只返回既有实例（聚焦语义由调用方处理）。
// 返回的实例状态码错误以 app_* 前缀区分，供上层映射为 SDK 错误码。
func (d *Daemon) prepareSandbox(ctx context.Context, manifestRaw []byte) (*sandboxInstance, bool, error) {
	m, err := appmanifest.Parse(manifestRaw)
	if err != nil {
		return nil, false, fmt.Errorf("apps_launch_invalid_manifest: %v", err)
	}
	seedHash, err := appmanifest.ManifestSeedHashHex(manifestRaw)
	if err != nil {
		return nil, false, fmt.Errorf("apps_launch_invalid_manifest: %v", err)
	}
	appHex := hex.EncodeToString(m.AppPublicKey)
	network, walletPub, err := d.currentWalletIdentity()
	if err != nil {
		return nil, false, fmt.Errorf("apps_launch_unavailable: %v", err)
	}
	if d.connectMgr == nil || d.connectMgr.LaunchHistory() == nil {
		return nil, false, fmt.Errorf("apps_launch_unavailable: launch history unavailable")
	}
	if d.connectMgr.LaunchHistory().FloorViolated(network, walletPub, appHex, m.AppVersion) {
		return nil, false, fmt.Errorf("app_version_downgrade: 应用版本低于本地最低版本")
	}
	// 原子认领：查找与登记之间不做异步操作。
	d.sandboxMu.Lock()
	if d.sandboxInstances == nil {
		d.sandboxInstances = map[string]*sandboxInstance{}
		d.sandboxByApp = map[string]string{}
	}
	// 清理过期未完成实例
	nowMs := time.Now().UnixMilli()
	for id, inst := range d.sandboxInstances {
		if inst.settled && !inst.active && inst.expiresAt > 0 && inst.expiresAt < nowMs {
			delete(d.sandboxInstances, id)
			if d.sandboxByApp[inst.appHex] == id {
				delete(d.sandboxByApp, inst.appHex)
			}
		}
	}
	if existingID, ok := d.sandboxByApp[appHex]; ok {
		if existing, ok := d.sandboxInstances[existingID]; ok {
			done := existing.done
			d.sandboxMu.Unlock()
			// 准备中实例不是已运行实例：等待同一启动结果，成功才聚焦，失败共享失败。
			select {
			case <-done:
			case <-ctx.Done():
				return nil, false, fmt.Errorf("apps_launch_unavailable: %v", ctx.Err())
			}
			d.sandboxMu.Lock()
			err := existing.err
			ready := existing.ready
			d.sandboxMu.Unlock()
			if err != nil {
				return nil, false, err
			}
			if !ready {
				return nil, false, fmt.Errorf("apps_launch_unavailable: sandbox instance not ready")
			}
			return existing, true, nil
		}
		delete(d.sandboxByApp, appHex)
	}
	// 同公钥占用：URL 已认证运行时拒绝 Files（验单后、取件前，检查与登记同处临界区）。
	for _, conn := range d.connectMgr.Connections().List() {
		if conn.ClosedAt != 0 || !strings.EqualFold(conn.AppKey, appHex) {
			continue
		}
		if auth, ok := d.connectMgr.AuthStore().FindByID(conn.AuthID); ok && auth.SandboxInstanceID == "" {
			d.sandboxMu.Unlock()
			return nil, false, fmt.Errorf("apps_launch_conflict: 已有相同应用在运行，请先关闭后再试。")
		}
	}
	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		d.sandboxMu.Unlock()
		return nil, false, fmt.Errorf("apps_launch_unavailable: %v", err)
	}
	inst := &sandboxInstance{
		done:      make(chan struct{}),
		runDone:   make(chan struct{}),
		id:        "sbx_" + hex.EncodeToString(tokenBytes[:8]),
		token:     hex.EncodeToString(tokenBytes),
		appHex:    appHex,
		aud:       "keymaster-app:" + appHex,
		raw:       manifestRaw,
		m:         m,
		seed:      seedHash,
		files:     map[string][]byte{},
		expiresAt: nowMs + 5*60*1000,
	}
	if transport, _ := ctx.Value(connectTransportKey).(*wsConn); transport != nil {
		transport.closeMu.Lock()
		closed := transport.closed
		inst.ownerID = transport.connID
		transport.closeMu.Unlock()
		if closed {
			d.sandboxMu.Unlock()
			return nil, false, context.Canceled
		}
	}
	d.sandboxInstances[inst.id] = inst
	d.sandboxByApp[appHex] = inst.id
	d.sandboxMu.Unlock()
	// 交接前持久化候选状态（不推进下限与频次）；失败不得继续交接。
	if perr := d.connectMgr.LaunchHistory().RecordPending(connect.LaunchRecord{
		AppPublicKeyHex: strings.ToLower(appHex), Network: network, WalletPublicKeyHex: strings.ToLower(walletPub),
		Pending: &connect.LaunchPending{ManifestSeedHashHex: seedHash, Version: m.AppVersion, Channel: "files", At: time.Now().UnixMilli()},
	}); perr != nil {
		wrapped := fmt.Errorf("apps_launch_unavailable: %v", perr)
		d.settleSandboxInstance(inst, wrapped)
		d.abortSandboxInstance(inst.id)
		return nil, false, wrapped
	}

	cleanup := func(err error) (*sandboxInstance, bool, error) {
		d.settleSandboxInstance(inst, err)
		d.abortSandboxInstance(inst.id)
		return nil, false, err
	}
	// 唯一哈希与总大小预算（执行前拒绝超限）
	unique := map[string]appmanifest.Resource{}
	order := []string{}
	var total int64
	for _, r := range m.Resources {
		h := r.SeedHashHex()
		if _, seen := unique[h]; !seen {
			unique[h] = r
			order = append(order, h)
			total += int64(r.Size)
			if total > sandboxMaxBundleBytes {
				return cleanup(fmt.Errorf("apps_launch_unavailable: 启动资源包超过 128 MiB 运行时限制"))
			}
		}
	}
	for _, h := range order {
		record := unique[h]
		data, ferr := d.fetchSandboxFile(ctx, h)
		if ferr != nil {
			return cleanup(fmt.Errorf("apps_launch_no_seller: %v", ferr))
		}
		if verr := record.VerifyFile(data); verr != nil {
			return cleanup(fmt.Errorf("apps_launch_invalid_manifest: 启动资源校验失败 %s: %v", h, verr))
		}
		inst.files[h] = data
	}
	d.settleSandboxInstance(inst, nil)
	return inst, false, nil
}

// settleSandboxInstance 终结准备状态并唤醒等待者（只 settled 一次）。
func (d *Daemon) settleSandboxInstance(inst *sandboxInstance, err error) {
	d.sandboxMu.Lock()
	if inst.settled {
		d.sandboxMu.Unlock()
		return
	}
	inst.settled = true
	inst.err = err
	if err != nil && !inst.runSettled {
		inst.runSettled = true
		inst.runErr = err
		close(inst.runDone)
	}
	if err == nil {
		inst.ready = true
	} else {
		delete(d.sandboxInstances, inst.id)
		if d.sandboxByApp[inst.appHex] == inst.id {
			delete(d.sandboxByApp, inst.appHex)
		}
	}
	close(inst.done)
	d.sandboxMu.Unlock()
}

// waitSandboxRunning 等待实例真正运行（finish 成功）或被中止；失败共享同一启动失败。
func (d *Daemon) waitSandboxRunning(ctx context.Context, inst *sandboxInstance) error {
	select {
	case <-inst.runDone:
	case <-ctx.Done():
		return fmt.Errorf("apps_launch_unavailable: %v", ctx.Err())
	}
	d.sandboxMu.Lock()
	defer d.sandboxMu.Unlock()
	if inst.runErr != nil {
		return inst.runErr
	}
	if !inst.active || d.sandboxInstances[inst.id] != inst {
		return fmt.Errorf("apps_launch_unavailable: sandbox instance not running")
	}
	return nil
}

// checkURLLoginAllowedLocked 在 sandboxMu 持有期间检查 URL 登录占用冲突；
// 调用方必须持 sandboxMu 并保持到授权保存完成，使检查与登记原子完成。
func (d *Daemon) checkURLLoginAllowedLocked(appHex string) error {
	if d.sandboxByApp[strings.ToLower(appHex)] != "" {
		return fmt.Errorf("已有相同应用在运行，请先关闭后再试。")
	}
	if d.connectMgr == nil {
		return nil
	}
	for _, conn := range d.connectMgr.Connections().List() {
		if conn.ClosedAt != 0 || !strings.EqualFold(conn.AppKey, appHex) {
			continue
		}
		if auth, ok := d.connectMgr.AuthStore().FindByID(conn.AuthID); ok && auth.SandboxInstanceID == "" {
			return fmt.Errorf("已有相同应用在运行，请先关闭后再试。")
		}
	}
	return nil
}

func (d *Daemon) sandboxInstanceByID(id string) (*sandboxInstance, bool) {
	d.sandboxMu.Lock()
	defer d.sandboxMu.Unlock()
	inst, ok := d.sandboxInstances[id]
	return inst, ok
}

func (d *Daemon) sandboxAuthValid(a connect.Auth) bool {
	if a.SandboxInstanceID == "" {
		return true
	}
	d.sandboxMu.Lock()
	defer d.sandboxMu.Unlock()
	inst := d.sandboxInstances[a.SandboxInstanceID]
	return inst != nil && inst.appHex == a.AppPublicKeyHex && inst.ready
}

// TCP 断开时浏览器可能来不及发送 abort。未登录的沙箱也要回收。
func (d *Daemon) closeWorkspaceSandboxes(owner string) {
	if owner == "" {
		return
	}
	d.sandboxMu.Lock()
	var ids []string
	for id, inst := range d.sandboxInstances {
		if inst.ownerID == owner {
			ids = append(ids, id)
		}
	}
	d.sandboxMu.Unlock()
	for _, id := range ids {
		d.abortSandboxInstance(id)
	}
}

// abortSandboxInstance 使实例绑定失效并回收：撤销其授权、取消待办。
func (d *Daemon) abortSandboxInstance(instanceID string) {
	d.sandboxMu.Lock()
	inst, ok := d.sandboxInstances[instanceID]
	if ok && !inst.runSettled {
		inst.runSettled = true
		inst.runErr = fmt.Errorf("apps_launch_unavailable: sandbox instance aborted")
		close(inst.runDone)
	}
	if ok && !inst.settled {
		inst.settled = true
		inst.err = fmt.Errorf("apps_launch_unavailable: sandbox instance aborted")
		close(inst.done)
	}
	if ok {
		delete(d.sandboxInstances, instanceID)
		if d.sandboxByApp[inst.appHex] == instanceID {
			delete(d.sandboxByApp, inst.appHex)
		}
	}
	d.sandboxMu.Unlock()
	if !ok || d.connectMgr == nil {
		return
	}
	for _, auth := range d.connectMgr.AuthStore().List() {
		if auth.SandboxInstanceID != instanceID {
			continue
		}
		d.connectMgr.SerializedAuthChange(func() {
			_ = d.connectMgr.AuthStore().RevokeByID(auth.AuthorizationID)
			d.connectMgr.Connections().Close(auth.AuthorizationID)
		})
		for _, pending := range d.connectMgr.Queue().List() {
			if pending.AuthorizationID != auth.AuthorizationID {
				continue
			}
			if pending.Status == "pending" {
				_, _, _ = d.connectMgr.Queue().Decide(pending.ID, "cancel")
			} else if pending.Status == "approved" {
				_, _ = d.connectMgr.Queue().AbandonApproved(pending.ID)
			}
			if pending.Method == "payment.pay" {
				d.rejectPaymentByApproval(pending, "sandbox-stopped")
			}
		}
	}
	d.publishConnect()
}

// verifiedConnectSource 只信任沙箱实例登记或有效 URL 发布记录，绝不采用页面自报身份。
// sandboxInstanceID 非空时身份只来自该实例（origin 须为实例逻辑受众）。
// sandboxDisplay 由已验应用单构造展示资料（图标为内嵌数据 URI，与启动记录视图一致）。
func sandboxDisplay(m *appmanifest.Manifest) apppublication.AppDisplay {
	icon := ""
	if len(m.Icon.Data) > 0 {
		icon = "data:" + m.Icon.MediaType + ";base64," + base64.StdEncoding.EncodeToString(m.Icon.Data)
	}
	return apppublication.AppDisplay{Name: m.Name, Description: m.Description, Icon: icon}
}

func (d *Daemon) verifiedConnectSource(params map[string]any, origin string, sandboxInstanceID string) (string, string, apppublication.AppDisplay, *apppublication.Publication, error) {
	if sandboxInstanceID != "" {
		inst, ok := d.sandboxInstanceByID(sandboxInstanceID)
		if !ok {
			return "", "", apppublication.AppDisplay{}, nil, fmt.Errorf("sandbox instance no longer active")
		}
		if origin != inst.aud {
			return "", "", apppublication.AppDisplay{}, nil, fmt.Errorf("sandbox audience mismatch")
		}
		return inst.appHex, inst.id, sandboxDisplay(inst.m), nil, nil
	}
	pub, present, err := connect.VerifiedPublication(params, origin)
	if err != nil {
		return "", "", apppublication.AppDisplay{}, nil, err
	}
	if !present {
		return "", "", apppublication.AppDisplay{}, nil, fmt.Errorf("verified App identity is required")
	}
	return pub.AppPublicKeyHex, "", pub.Display(), pub, nil
}

// ensureBuiltinApps 按当前网络配置补齐内置行（重复调用不增行、不计数）。
func (d *Daemon) ensureBuiltinApps(network, walletPub string) error {
	entries, err := servicecatalog.BuiltinApps(network)
	if err != nil {
		return err
	}
	list := make([]connect.BuiltinEntry, 0, len(entries))
	for _, e := range entries {
		list = append(list, connect.BuiltinEntry{ID: e.ID, Name: e.Name, URL: e.URL})
	}
	return d.connectMgr.LaunchHistory().EnsureBuiltin(network, walletPub, list)
}

// canonicalEntryEq 比较两个入口 URL 的规范形式（精确入口匹配，不以同源代替）。
func canonicalEntryEq(a, b string) bool {
	ca, _, ea := connect.CanonicalEntryURL(strings.TrimSpace(a))
	cb, _, eb := connect.CanonicalEntryURL(strings.TrimSpace(b))
	return ea == nil && eb == nil && ca == cb
}

// builtinHintForVerifiedEntry 仅当经实际来源核对的入口与内置配置精确匹配时返回内置标识。
// 签名列表中的其他 URL 不参与内置身份推断（发布者签名不能证明控制全部声明域名）。
func (d *Daemon) builtinHintForVerifiedEntry(network string, verifiedURL string) string {
	if verifiedURL == "" {
		return ""
	}
	entries, err := servicecatalog.BuiltinApps(network)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if canonicalEntryEq(entry.URL, verifiedURL) {
			return entry.ID
		}
	}
	return ""
}

// signedEntryForOrigin 取签名列表中来源匹配的第一条完整入口（保留路径/查询/片段）。
func signedEntryForOrigin(pub *apppublication.Publication, origin string) string {
	if pub == nil {
		return ""
	}
	for _, entry := range pub.URLs {
		if _, entryOrigin, err := connect.CanonicalEntryURL(entry.Address); err == nil && entryOrigin == origin {
			return entry.Address
		}
	}
	return ""
}

// launchDisplayName 从记录当前版本资料解析展示名（未绑定内置行用配置名称）。
func launchDisplayName(r connect.LaunchRecord) string {
	name := ""
	if r.LastChannel == "files" {
		name = r.FilesDisplay.Name
	} else {
		name = r.URLDisplay.Name
	}
	if name == "" {
		name = r.ConfigName
	}
	return name
}

// recordLaunchSuccess 记录一次真实启动成功（钱包本地启动记录）。
// 返回错误供调用方撤销刚建立的授权/拒绝成功回执；instanceID 非空时去重计数。
// builtinID 非空时验明的身份将与内置行合并（首次绑定）。
func (d *Daemon) recordLaunchSuccess(network, walletPub, appHex, version, channel string, display apppublication.AppDisplay, url string, manifestSeedHash string, manifestRaw []byte, instanceID, builtinID string) error {
	if d.connectMgr == nil || d.connectMgr.LaunchHistory() == nil {
		return fmt.Errorf("launch history unavailable")
	}
	rec := connect.LaunchRecord{
		AppPublicKeyHex:      strings.ToLower(appHex),
		Network:              network,
		WalletPublicKeyHex:   strings.ToLower(walletPub),
		BuiltinID:            builtinID,
		CurrentVersion:       version,
		LastChannel:          channel,
		LastSuccessAt:        time.Now().UnixMilli(),
		LastCommitInstanceId: instanceID,
	}
	switch channel {
	case "url":
		rec.URL = url
		rec.URLDisplay = display
	default:
		rec.LastChannel = "files"
		rec.FilesManifestSeedHashHex = manifestSeedHash
		rec.FilesDisplay = display
		if manifestRaw != nil {
			rec.ManifestB64 = base64.StdEncoding.EncodeToString(manifestRaw)
		}
	}
	return d.connectMgr.LaunchHistory().RecordSuccess(rec)
}

func (d *Daemon) sandboxManifestRaw(ctx context.Context, seedHashHex string) ([]byte, error) {
	seedHashHex = strings.ToLower(seedHashHex)
	if network, walletPub, err := d.currentWalletIdentity(); err == nil && d.connectMgr != nil && d.connectMgr.LaunchHistory() != nil {
		if rec, ok := d.connectMgr.LaunchHistory().FindByManifestSeedHash(network, walletPub, seedHashHex); ok {
			if raw, derr := base64.StdEncoding.DecodeString(rec.ManifestB64); derr == nil {
				if got, gerr := appmanifest.ManifestSeedHashHex(raw); gerr == nil && strings.EqualFold(got, seedHashHex) {
					return raw, nil
				}
				return nil, fmt.Errorf("apps_launch_invalid_manifest: saved manifest mismatch")
			}
		}
	}
	return d.fetchSandboxFile(ctx, seedHashHex)
}

func (d *Daemon) sandboxPrepareResponse(inst *sandboxInstance) kmapi.ConnectFilesPrepareResponse {
	d.sandboxMu.Lock()
	active := inst.active
	d.sandboxMu.Unlock()
	// 只有首次接管者可拿到 prepared，复用者已在外层等待 finish。
	status := "prepared"
	token := inst.token
	if active {
		status = "focused"
		token = "" // 已有实例运行中：重复请求不下发实例令牌，无建视图资格
	}
	resources := []kmapi.ConnectFilesResourceView{}
	for _, r := range inst.m.Resources {
		resources = append(resources, kmapi.ConnectFilesResourceView{SeedHashHex: r.SeedHashHex(), Mime: r.MIME, Size: int64(r.Size)})
	}
	return kmapi.ConnectFilesPrepareResponse{
		InstanceID:          inst.id,
		Token:               token,
		AppPublicKeyHex:     inst.appHex,
		AppVersion:          inst.m.AppVersion,
		Name:                &inst.m.Name,
		Description:         &inst.m.Description,
		ManifestSeedHashHex: inst.seed,
		EntrySeedHashHex:    hex.EncodeToString(inst.m.Entry),
		Resources:           resources,
		ExpiresAt:           inst.expiresAt,
		Status:              &status,
	}
}

func sandboxManifestFromRequest(p kmapi.ConnectFilesPrepareRequest, attachments map[string][]byte, fetch func() ([]byte, error)) ([]byte, error) {
	if raw := attachments["manifest"]; len(raw) > 0 {
		return raw, nil
	}
	for _, v := range attachments {
		if len(v) > 0 {
			return v, nil
		}
	}
	if p.ManifestSeedHashHex != nil && *p.ManifestSeedHashHex != "" {
		return fetch()
	}
	return nil, fmt.Errorf("apps_launch_invalid_manifest: manifest attachment or seed hash required")
}

func (d *Daemon) opConnectFilesPrepare(ctx context.Context, p kmapi.ConnectFilesPrepareRequest, attachments map[string][]byte) (any, map[string][]byte, *kmapi.ErrorDetail) {
	if e := d.sandboxAccess(ctx); e != nil {
		return nil, nil, e
	}
	var inst *sandboxInstance
	var reused bool
	if p.InstanceID != nil && *p.InstanceID != "" {
		d.sandboxMu.Lock()
		inst = d.sandboxInstances[*p.InstanceID]
		transport, _ := ctx.Value(connectTransportKey).(*wsConn)
		if inst == nil || !inst.ready || (inst.ownerID != "" && (transport == nil || transport.connID != inst.ownerID) && !inst.active) {
			d.sandboxMu.Unlock()
			return nil, nil, errDetail(kmapi.ErrNotFound, "sandbox instance unavailable")
		}
		reused = inst.handedOff || inst.active
		inst.handedOff = true
		d.sandboxMu.Unlock()
	} else {
		raw, err := sandboxManifestFromRequest(p, attachments, func() ([]byte, error) {
			return d.sandboxManifestRaw(ctx, *p.ManifestSeedHashHex)
		})
		if err != nil {
			return nil, nil, errDetail(kmapi.ErrBadRequest, err.Error())
		}
		inst, reused, err = d.prepareSandbox(ctx, raw)
		if err != nil {
			return nil, nil, sandboxErrDetail(err)
		}
		if !reused {
			d.sandboxMu.Lock()
			inst.handedOff = true
			d.sandboxMu.Unlock()
		}
	}
	if reused {
		// 已有实例（准备中或运行中）：等待同一启动结果；只有首次创建者拿到
		// prepared 并建立视图，后续请求者返回 focused 且不另建沙箱。
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		werr := d.waitSandboxRunning(waitCtx, inst)
		cancel()
		if werr != nil {
			return nil, nil, sandboxErrDetail(werr)
		}
	}
	return d.sandboxPrepareResponse(inst), nil, nil
}

func (d *Daemon) opConnectFilesChunk(ctx context.Context, p kmapi.ConnectFilesChunkRequest) (any, map[string][]byte, *kmapi.ErrorDetail) {
	if e := d.sandboxAccess(ctx); e != nil {
		return nil, nil, e
	}
	inst, ok := d.sandboxInstanceByID(p.InstanceID)
	if !ok {
		return nil, nil, errDetail(kmapi.ErrNotFound, "sandbox instance no longer active")
	}
	data, ok := inst.files[p.SeedHashHex]
	if !ok {
		return nil, nil, errDetail(kmapi.ErrNotFound, "sandbox resource unknown")
	}
	offset := p.Offset
	if offset < 0 || offset > int64(len(data)) {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "chunk offset out of range")
	}
	end := offset + sandboxChunkBytes
	if end > int64(len(data)) {
		end = int64(len(data))
	}
	chunk := append([]byte(nil), data[offset:end]...)
	return kmapi.ConnectFilesChunkResponse{NextOffset: end, Complete: end >= int64(len(data))}, map[string][]byte{"content": chunk}, nil
}

func (d *Daemon) opConnectFilesFinish(ctx context.Context, p kmapi.ConnectFilesFinishRequest) (any, *kmapi.ErrorDetail) {
	if e := d.sandboxAccess(ctx); e != nil {
		return nil, e
	}
	inst, ok := d.sandboxInstanceByID(p.InstanceID)
	if !ok {
		return nil, errDetail(kmapi.ErrNotFound, "sandbox instance no longer active")
	}
	// 文档 load 后提交，工作区断开时不得重新激活已被撤销的实例。
	network, walletPub, werr := d.currentWalletIdentity()
	if werr != nil {
		return nil, errDetail(kmapi.ErrInternal, werr.Error())
	}
	d.sandboxMu.Lock()
	defer d.sandboxMu.Unlock()
	if d.sandboxInstances[inst.id] != inst || !inst.ready || !inst.handedOff {
		return nil, errDetail(kmapi.ErrNotFound, "sandbox instance no longer active")
	}
	if transport, _ := ctx.Value(connectTransportKey).(*wsConn); inst.ownerID != "" && (transport == nil || transport.connID != inst.ownerID) {
		return nil, errDetail(kmapi.ErrOriginRejected, "sandbox belongs to another workspace")
	}
	// 提交前复核版本下限：装配期间更高版本已成功时不得提交旧版本。
	if d.connectMgr.LaunchHistory().FloorViolated(network, walletPub, inst.appHex, inst.m.AppVersion) {
		return nil, errDetail(kmapi.ErrOriginRejected, "app_version_downgrade: 应用版本低于本地最低版本")
	}
	display := sandboxDisplay(inst.m)
	if err := d.recordLaunchSuccess(network, walletPub, inst.appHex, inst.m.AppVersion, "files", display, "", inst.seed, inst.raw, inst.id, ""); err != nil {
		return nil, errDetail(kmapi.ErrInternal, "启动记录持久化失败")
	}
	inst.active = true
	inst.expiresAt = 0
	if !inst.runSettled {
		inst.runSettled = true
		close(inst.runDone)
	}
	return kmapi.ConnectFilesFinishResponse{InstanceID: inst.id, AppPublicKeyHex: inst.appHex, ManifestSeedHashHex: inst.seed}, nil
}

func (d *Daemon) opConnectFilesAbort(ctx context.Context, p kmapi.ConnectFilesAbortRequest) (any, *kmapi.ErrorDetail) {
	if e := d.sandboxAccess(ctx); e != nil {
		return nil, e
	}
	d.abortSandboxInstance(p.InstanceID)
	return kmapi.Ok{Ok: true}, nil
}

func (d *Daemon) opConnectLauncherList(ctx context.Context) (any, *kmapi.ErrorDetail) {
	if e := d.sandboxAccess(ctx); e != nil {
		return nil, e
	}
	network, walletPub, err := d.currentWalletIdentity()
	if err != nil {
		return nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	// 列表前按当前网络配置补齐内置行：断网、重复解锁均不增加行或计数。
	if err := d.ensureBuiltinApps(network, walletPub); err != nil {
		return nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	records := d.connectMgr.LaunchHistory().List(network, walletPub)
	views := []kmapi.ConnectLaunchRecordView{}
	for _, r := range records {
		view := kmapi.ConnectLaunchRecordView{
			ID: r.ID, Type: r.Type,
			SuccessCount: r.SuccessCount, LastSuccessAt: r.LastSuccessAt,
		}
		if r.Type == connect.LaunchTypeBuiltin && r.BuiltinID != "" {
			id := r.BuiltinID
			view.BuiltinID = &id
		}
		if r.AppPublicKeyHex != "" {
			view.AppPublicKeyHex = &r.AppPublicKeyHex
		}
		if r.CurrentVersion != "" {
			view.AppVersion = &r.CurrentVersion
		}
		if r.LastChannel != "" {
			view.Channel = &r.LastChannel
		}
		if name := launchDisplayName(r); name != "" {
			view.Name = &name
		}
		if r.LastChannel == "files" {
			if r.FilesDisplay.Description != "" {
				view.Description = &r.FilesDisplay.Description
			}
			if r.ManifestB64 != "" {
				if raw, derr := base64.StdEncoding.DecodeString(r.ManifestB64); derr == nil {
					if m, perr := appmanifest.Parse(raw); perr == nil {
						icon := "data:" + m.Icon.MediaType + ";base64," + base64.StdEncoding.EncodeToString(m.Icon.Data)
						view.Icon = &icon
					}
				}
			}
		} else {
			if r.URLDisplay.Description != "" {
				view.Description = &r.URLDisplay.Description
			}
			if r.URLDisplay.Icon != "" {
				view.Icon = &r.URLDisplay.Icon
			}
		}
		if entry := r.LaunchURL(); entry != "" {
			view.URL = &entry
		}
		if r.FilesManifestSeedHashHex != "" {
			s := r.FilesManifestSeedHashHex
			view.ManifestSeedHashHex = &s
		}
		views = append(views, view)
	}
	return kmapi.ConnectLaunchHistoryView{Records: views}, nil
}

// abortSandboxesByApp 中止该公钥的全部沙箱实例（撤销其授权、取消待批）。
func (d *Daemon) abortSandboxesByApp(appHex string) {
	d.sandboxMu.Lock()
	var ids []string
	for id, inst := range d.sandboxInstances {
		if strings.EqualFold(inst.appHex, appHex) {
			ids = append(ids, id)
		}
	}
	d.sandboxMu.Unlock()
	for _, id := range ids {
		d.abortSandboxInstance(id)
	}
}

// opConnectLauncherRemove 按本地标识完整删除已登记的非内置 App。
// 后台复核行类型（不信任页面的可删除标记）：内置项（含未绑定）拒绝。
// 顺序：串行复核 → 释放冻结 → 中止沙箱 → 统一清理授权/数据 → 最后删主行。
// 不持久化删除进度：失败保留主行，用户重新点击删除从头重试（步骤幂等）。
func (d *Daemon) opConnectLauncherRemove(ctx context.Context, p kmapi.ConnectLauncherRemoveRequest) (any, *kmapi.ErrorDetail) {
	if e := d.sandboxAccess(ctx); e != nil {
		return nil, e
	}
	recordID := strings.TrimSpace(p.ID)
	if recordID == "" {
		return nil, errDetail(kmapi.ErrBadRequest, "记录标识必填")
	}
	network, walletPub, err := d.currentWalletIdentity()
	if err != nil {
		return nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	d.appDeleteMu.Lock()
	defer d.appDeleteMu.Unlock()
	row, ok := d.connectMgr.LaunchHistory().GetByID(network, walletPub, recordID)
	if !ok {
		return nil, errDetail(kmapi.ErrNotFound, "应用记录不存在")
	}
	if row.Type == connect.LaunchTypeBuiltin {
		return nil, errDetail(kmapi.ErrOriginRejected, "系统内置应用不可删除")
	}
	if row.AppPublicKeyHex == "" {
		return nil, errDetail(kmapi.ErrBadRequest, "应用记录缺少已验证公钥")
	}
	pd := connect.PendingDeletion{
		Network: network, WalletPublicKey: walletPub,
		RecordID: recordID, AppPublicKeyHex: row.AppPublicKeyHex,
	}
	pubkey := pd.AppPublicKeyHex
	// 先释放待审批付款的冻结输入：释放失败中止删除并保留主行，
	// 用户重新点击删除时按现存付款记录与冻结重新尝试释放。
	if rerr := d.releaseFrozenPaymentsForAppDelete(network, walletPub, pubkey); rerr != nil {
		return nil, errDetail(kmapi.ErrInternal, "删除未完成：冻结付款释放失败："+rerr.Error())
	}
	// 先关闭实例与连接并收敛在途写入，再清理持久数据；清理产生的状态
	// 变化同样纳入删除范围，迟到回调由删除守卫拒绝。
	d.abortSandboxesByApp(pubkey)
	if cerr := d.connectMgr.CleanupDeletedApp(pd); cerr != nil {
		return nil, errDetail(kmapi.ErrInternal, "删除未完成："+cerr.Error())
	}
	d.publishConnect()
	return kmapi.Ok{Ok: true}, nil
}

// sandboxErrDetail 把准备错误映射为守护进程错误（消息保留 apps_* 码供上层映射）。
func sandboxErrDetail(err error) *kmapi.ErrorDetail {
	return errDetail(kmapi.ErrBadRequest, err.Error())
}

// execAppsLaunch 执行已连接应用的 apps.launch：手势核对（SDK 激活快照 +
// 宿主浏览器结论不矛盾）、清单解析与实例准备。结果含内部 sandboxInstanceId
// 供 CLI Web 宿主建视图，宿主在回复 App 前必须移除该字段。
func (d *Daemon) execAppsLaunch(ctx context.Context, auth connect.Auth, paramsSnap map[string]any, attachments map[string][]byte, p kmapi.ConnectExecRequest) (any, *kmapi.ErrorDetail) {
	ua, _ := paramsSnap["userActivation"].(map[string]any)
	isActive, _ := ua["isActive"].(bool)
	if !isActive {
		return nil, errDetail(kmapi.ErrBadRequest, "apps_launch_gesture_required: apps.launch requires a user gesture")
	}
	if p.UserActivationActive != nil && !*p.UserActivationActive {
		return nil, errDetail(kmapi.ErrBadRequest, "apps_launch_gesture_required: browser user activation is not active")
	}
	var raw []byte
	if m := attachments["manifest"]; len(m) > 0 {
		raw = m
	} else {
		for _, v := range attachments {
			if len(v) > 0 {
				raw = v
				break
			}
		}
	}
	if len(raw) == 0 {
		seedHash, _ := paramsSnap["manifestSeedHashHex"].(string)
		if seedHash == "" {
			return nil, errDetail(kmapi.ErrBadRequest, "apps_launch_invalid_manifest: manifest or manifestSeedHashHex required")
		}
		fetched, err := d.sandboxManifestRaw(ctx, seedHash)
		if err != nil {
			return nil, errDetail(kmapi.ErrBadRequest, "apps_launch_no_seller: "+err.Error())
		}
		raw = fetched
		if got, gerr := appmanifest.ManifestSeedHashHex(raw); gerr != nil || !strings.EqualFold(got, strings.ToLower(seedHash)) {
			return nil, errDetail(kmapi.ErrBadRequest, "apps_launch_invalid_manifest: manifest seed hash mismatch")
		}
	}
	inst, reused, err := d.prepareSandbox(ctx, raw)
	if err != nil {
		return nil, sandboxErrDetail(err)
	}
	status := "launched"
	if reused {
		// 只有已运行实例可聚焦；仍在装配的实例等待同一启动的运行结果，失败共享失败。
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		werr := d.waitSandboxRunning(waitCtx, inst)
		cancel()
		if werr != nil {
			return nil, sandboxErrDetail(werr)
		}
		status = "focused"
	}
	return map[string]any{
		"status":              status,
		"appPublicKeyHex":     inst.appHex,
		"manifestSeedHashHex": inst.seed,
		"sandboxInstanceId":   inst.id,
	}, nil
}

func stringOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
