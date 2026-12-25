// CLI Web 官方 Receiver：接收外部 App 请求，经 APIProtocol 调用后台 Connect 模块。
// WS 连接本身即 CLI Web 来源（同源 /api/ws），不与外部 App 来源混淆；
// 后台核验 App 身份、授权绑定与运行代际。实现对照官方 Receiver 类型：
// peer/lifecycle/identity 由宿主提供，取消只通知宿主，回复只发给当前有效绑定。
import { KeymasterConnectReceiver } from 'keymaster-connect/server';
import { getClient, getInstanceId } from './client.js';

// 开发诊断不记录正文、附件、来源或授权凭据。
function traceApproval(stage, details) {
  if (import.meta.env.DEV) console.debug('[connect.approval]', stage, details);
}

const pendingApproval = new Map(); // approvalId -> { approvalId, ctx, method, origin, reqId, receiver }
// 授权与在途请求按 Receiver（具体连接上下文）隔离：同源多连接不得串用。
// popup 有独立单例 Receiver；钱包启动的每个窗口/iframe 各有一个官方 Receiver。
const inflightByReceiver = new Map(); // Receiver -> Map<reqId, { abort: AbortController }>
const authzByReceiver = new Map(); // Receiver -> Map<origin, authorizationId>（登录成功后绑定）

let receiver = null;
let cachedGeneration = '';
// popup 对端引用在对端关闭后可能直接消失：初始化时捕获，丢失即视为关闭。
let popupOpenerAtInit = null;
try { popupOpenerAtInit = window.opener || null; } catch { popupOpenerAtInit = null; }
// 钱包主动启动的应用：每个启动上下文一个官方 Receiver（appView 模式）。
// 窗口方式 source 为预留的 child window；iframe 方式为 iframe contentWindow。
// 窗口关闭、卸载或后台重启后由钱包整体生命周期 teardown 丢弃旧上下文，
// 旧启动上下文不得继续建立连接。
const appKeys = new Map();
const launchedApps = new Map(); // handle -> { receiver, holder }
let launchedSeq = 0;

function inflightOf(recv) {
  let m = inflightByReceiver.get(recv);
  if (!m) { m = new Map(); inflightByReceiver.set(recv, m); }
  return m;
}

function authzOf(recv) {
  let m = authzByReceiver.get(recv);
  if (!m) { m = new Map(); authzByReceiver.set(recv, m); }
  return m;
}

function isReceiverAlive(recv) {
  if (!recv) return false;
  if (recv === receiver) return true;
  return [...launchedApps.values()].some((app) => app.receiver === recv);
}

// 认领执行前核对原请求上下文、连接世代与实际来源仍有效：
// 注册表存续、来源窗口未关闭、官方 Receiver 权威校验（pending 持有、
// 世代一致、绑定有效）三者缺一即视为失效。popup teardown 后 clear() 已丢弃
// 协议运行态旧上下文无法再通过校验。
function isContextAlive(entry) {
  const recv = (entry && entry.receiver) || receiver;
  if (!recv || !entry || !entry.ctx) return false;
  const registered = recv === receiver || [...launchedApps.values()].some((app) => app.receiver === recv);
  if (!registered) return false;
  try {
    const src = entry.ctx.source;
    if (!src || src.closed) return false;
  } catch {
    return false;
  }
  try {
    recv.assertCurrent(entry.ctx);
  } catch {
    return false;
  }
  return true;
}

// 终结该连接的后台运行态（不恢复旧连接）：窗口/连接 teardown 时尽力上报。
// 上报为宿主内部清理，不等待回复，也不要求应用在关闭时通知。
function endConnectionsForReceiver(recv) {
  const m = authzByReceiver.get(recv);
  if (!m || m.size === 0) return;
  const ids = [...m.values()];
  getClient().then((c) => Promise.allSettled(
    ids.map((authorizationId) => c.call(undefined, 'connect.connection.pause', { authorizationId })),
  )).catch(() => { /* 卸载/断连时尽力而为，后台以其终态与收敛为准 */ });
}

// 丢弃某连接的本地待审批映射；后台待办尽力取消（已终态的不强行回滚）。
// 已进入不可逆阶段的业务仍按后台原有终态处理，不宣称取消成功。
function dropPendingForReceiver(recv) {
  const ids = [...pendingApproval.entries()].filter(([, p]) => p.receiver === recv).map(([id]) => id);
  for (const approvalId of ids) pendingApproval.delete(approvalId);
  if (ids.length === 0) return;
  getClient().then((c) => Promise.allSettled(
    ids.map((approvalId) => c.call(undefined, 'connect.approvals.decide', { approvalId, decision: 'cancel' })),
  )).catch(() => { /* 卸载/断连时尽力而为，后台以其终态为准 */ });
}

function toArrayBuffer(u8) {
  if (u8 instanceof ArrayBuffer) return u8.slice(0);
  const copy = new Uint8Array(u8.length);
  copy.set(u8);
  return copy.buffer;
}

function toBinaryField(u8, mime) {
  const field = { $type: 'binary', bytes: toArrayBuffer(u8) };
  if (mime) field.mime = mime;
  return field;
}

function bytesOf(value) {
  if (!value) return null;
  if (value instanceof Uint8Array) return value;
  if (value instanceof ArrayBuffer) return new Uint8Array(value);
  if (value && value.$type === 'binary' && value.bytes) return bytesOf(value.bytes);
  return null;
}

export function getPendingApprovals() {
  return pendingApproval;
}

function receiverLifecycle() {
  return { walletGeneration: cachedGeneration, runGeneration: getInstanceId() || cachedGeneration };
}

async function receiverIdentity() {
  const c = await getClient();
  const st = await c.status();
  if (!st.initialized || !st.network || !st.publicKey) throw new Error('钱包未就绪');
  return { bsvNetwork: st.network, publicKeyHex: st.publicKey };
}

function receiverSend(target, origin, message) {
  target.postMessage(message, origin);
}

// 永久活动记录回传：实际发出的结果/事件报文（Receiver onMessageSent）
// 必须携带宿主生成的永久操作 ID 精确回填同一操作；请求快照随 exec
// 附件先行提交。这是 Web↔Go 内部约定，App 无法到达 activity.result 分支。
const activityOps = new WeakMap();
function makeActivityReporter() {
  return (info) => {
    try {
      const message = info?.message;
      if (!message) return;
      const attachments = { activityResultMessage: new TextEncoder().encode(JSON.stringify(message)) };
      const opId = activityOps.get(info.context);
      if (opId) attachments.activityOperationId = new TextEncoder().encode(opId);
      void getClient()
        .then(client => client.callWithBinary(undefined, 'connect.request.exec', { method: 'activity.result', origin: info.origin || '' }, attachments))
        .catch((e) => { traceApproval("activity.report.failed", { method: info.context?.method || '', error: String(e?.message || e) }); });
    } catch (e) {
      traceApproval("activity.report.failed", { method: info.context?.method || '', error: String(e?.message || e) });
    }
  };
}

function activityRequestAttachment(req, opId) {
  try {
    if (!req.messageSnapshot) return {};
    const attachments = { activityRequestMessage: new TextEncoder().encode(JSON.stringify(req.messageSnapshot)) };
    // 操作 ID 由本可信宿主生成（crypto.randomUUID），App 不得指定；后台校验格式与唯一性。
    if (opId) attachments.activityOperationId = new TextEncoder().encode(opId);
    return attachments;
  } catch {
    return {};
  }
}

// 钱包主动启动：向后台签发一次性令牌（钱包管理上下文，需已初始化并解锁）。
// 前端不能自行生成授权；后台按 App 记录标识解析可信目标并绑定，不接受页面自报 URL。
export async function issueLaunchToken(origin, target = {}) {
  const c = await getClient();
  return c.call(undefined, 'connect.launch.issue', { recordId: target.recordId || '' });
}

// 登记钱包启动的应用上下文。origin 为应用精确来源；getSource 返回
// 预留窗口（窗口方式）或 iframe contentWindow（页内方式），就绪前可为 null；
// kind 区分 'window'（独立窗口，页面导航不得误终止）与 'iframe'（随展示关闭）。
// 返回句柄；其生命周期归钱包整体管理，见 teardownLaunchedApp。
// 启动令牌与具体启动 Receiver 一一绑定：同源不同窗口不能串用令牌。
const launchTokenByReceiver = new WeakMap();

/** 后台签发令牌后由展示方调用，把令牌绑定到本次启动的 Receiver。 */
export function bindLaunchToken(handle, token) {
  const entry = launchedApps.get(handle);
  if (!entry || !token) return false;
  launchTokenByReceiver.set(entry.receiver, token);
  return true;
}

export function registerLaunchedApp({ origin, getSource, kind = 'window', child = null }) {
  const holder = { origin, getSource, kind, child };
  const appReceiver = new KeymasterConnectReceiver({
    peer: () => ({ mode: 'appView', origin: holder.origin, source: holder.getSource() || null }),
    lifecycle: receiverLifecycle,
    identity: receiverIdentity,
    send: receiverSend,
    onMessageSent: makeActivityReporter(),
  });
  const handle = `launched-${++launchedSeq}`;
  launchedApps.set(handle, { receiver: appReceiver, holder });
  return handle;
}

// 沙箱应用上下文：不透明来源 iframe，逻辑受众为 keymaster-app:<pubkey>。
// 业务流量只走承载页转交的专属业务 MessagePort（端口适配器为 Receiver peer），
// 窗口消息不能认领沙箱身份；URL Receiver 不放宽。
export function registerSandboxApp({ aud, sandboxInstanceId, onEntryLoaded, onEntryError }) {
  const holder = { origin: aud, aud, sandboxInstanceId, kind: 'sandbox', child: null, port: null, portHandler: null, closedByHost: false, onEntryLoaded, onEntryError, adapter: null, getSource: null };
  holder.adapter = {
    get closed() { return holder.closedByHost; },
    postMessage(message) { try { holder.port?.postMessage(message); } catch { /* 端口已失效 */ } },
  };
  holder.getSource = () => holder.adapter;
  const appReceiver = new KeymasterConnectReceiver({
    peer: () => ({ mode: 'sandbox', source: holder.adapter, aud: holder.aud }),
    lifecycle: receiverLifecycle,
    identity: receiverIdentity,
    send: receiverSend,
    onMessageSent: makeActivityReporter(),
  });
  const handle = `launched-${++launchedSeq}`;
  launchedApps.set(handle, { receiver: appReceiver, holder });
  return handle;
}

/** 绑定承载页转交的业务端口：此后该实例的全部业务流量只走端口。 */
export function attachSandboxPort(handle, port) {
  const app = launchedApps.get(handle);
  if (!app || !port) return;
  const holder = app.holder;
  if (holder.port) return; // 每个实例只接受首次合法业务端口交接，后续端口一律忽略。
  holder.port = port;
  const handler = async (ev) => {
    const data = ev.data || {};
    if (data.type === 'keymaster-sandbox-entry-loaded') { holder.onEntryLoaded?.(); return; }
    if (data.type === 'keymaster-sandbox-entry-error') { holder.onEntryError?.(String(data.message || '沙箱入口运行失败')); return; }
    if (data.type === 'keymaster-sandbox-port-bound') return;
    const msg = { source: holder.adapter, origin: 'null', data, userActivation: ev.userActivation ? { isActive: ev.userActivation.isActive === true } : null };
    try {
      const cancelled = app.receiver.acceptCancel(msg);
      if (cancelled) { await handleCancel(app.receiver, cancelled); return; }
      let req = null;
      try { req = await app.receiver.accept(msg); } catch { return; }
      if (!req) return;
      handleRequest(req, app.receiver).catch((e) => {
        try { app.receiver.replyError(req, { code: 'internal_error', message: String(e?.message || e) }); } catch { /* ignore */ }
        inflightByReceiver.get(app.receiver)?.delete(req.id);
      });
    } catch { /* ignore */ }
  };
  holder.portHandler = handler;
  port.addEventListener('message', handler);
  try { port.start?.(); } catch { /* 已启动端口重复 start 无害 */ }
}

function sandboxInfoForReceiver(recv) {
  for (const app of launchedApps.values()) {
    if (app.receiver === recv && app.holder.kind === 'sandbox') return app.holder;
  }
  return null;
}

// apps.launch 成功后后台返回内部实例引用；宿主据此在工作区建立沙箱视图。
let sandboxInstanceHandler = null;
export function setSandboxInstanceHandler(fn) { sandboxInstanceHandler = fn; }

// 只允许聚焦本页 Receiver 实际持有目标授权的外部窗口。
export function focusConnectedOpener(connections) {
  const ids = authzByReceiver.get(receiver);
  if (!ids || !connections.some(({ origin, authId }) => authId && ids.get(origin) === authId)) return;
  try {
    if (popupOpenerAtInit && window.opener === popupOpenerAtInit && !popupOpenerAtInit.closed) popupOpenerAtInit.focus();
  } catch (error) {
    if (import.meta.env.DEV) console.debug('[connect] opener focus failed', { name: error?.name });
  }
}

export function launchedAppState(handle) {
  const app = launchedApps.get(handle);
  if (!app) return { valid: false };
  return { valid: !appKeys.has(app.receiver) || !!authzByReceiver.get(app.receiver)?.size, applicationKey: appKeys.get(app.receiver), authorizationIds: [...(authzByReceiver.get(app.receiver)?.values() || [])] };
}

// 关闭/卸载/后台重启时处理启动连接：中止该连接的在途请求、取消该连接尚未批准的
// 后台待办（已终态的不强行回滚）、尽力发送官方 closing 通知、丢弃协议运行态与本地授权映射，
// 而不是只从 Map 删除入口后任其超时，更不让已关闭连接的待办继续执行。
// 退出（logout）只撤销该连接实际持有的授权；此处不主动撤销后台授权，
// 后续重建连接创建独立授权，后台重启则整批失效。
export function teardownLaunchedApp(handle, { notify = true } = {}) {
  const app = launchedApps.get(handle);
  if (!app) return false;
  launchedApps.delete(handle);
  const recv = app.receiver;
  if (app.holder.kind === 'sandbox') {
    app.holder.closedByHost = true;
    if (app.holder.port && app.holder.portHandler) {
      try { app.holder.port.removeEventListener('message', app.holder.portHandler); } catch { /* ignore */ }
    }
    app.holder.port?.close();
    app.holder.port = null;
    app.holder.portHandler = null;
  }
  let source = null;
  try { source = app.holder.getSource() || null; } catch { source = null; }
  const inflight = inflightByReceiver.get(recv);
  if (inflight) {
    for (const entry of inflight.values()) {
      try { entry.abort.abort(); } catch { /* ignore */ }
    }
  }
  inflightByReceiver.delete(recv);
  launchTokenByReceiver.delete(recv);
  endConnectionsForReceiver(recv);
  authzByReceiver.delete(recv);
  appKeys.delete(recv);
  dropPendingForReceiver(recv);
  try {
    if (notify && source && !source.closed) recv.sendClosing(source);
  } catch { /* 窗口退出不重试推送。 */ }
  try { recv.clear(); } catch { /* ignore */ }
  return true;
}

// 定期收殓已关闭的启动窗口：与显式关闭同等的完整 teardown。
// iframe 随展示关闭由展示方 teardown；页面导航不得误终止独立窗口。
export function sweepClosedLaunchedApps() {
  for (const [handle, app] of [...launchedApps]) {
    if (app.holder.kind !== 'window') continue;
    let closed = false;
    try { closed = !app.holder.child || app.holder.child.closed; } catch { closed = true; }
    if (closed) teardownLaunchedApp(handle);
  }
}

// 定期收殓传输对端已关闭的 popup 连接：应用页关闭后钱包侧不再持有其待办，
// 与显式关闭同等的完整 teardown（含取消该连接后台待办）。
// 直接打开的钱包没有 popup 对端，不处理；独立窗口由启动 sweeper 另行收殓。
export function sweepClosedPopup() {
  if (!receiver) return;
  let opener = null;
  try { opener = window.opener || null; } catch { opener = null; }
  if (!opener) {
    // 对端关闭后引用可能直接消失：初始化时存在现已丢失即视为关闭。
    if (!popupOpenerAtInit) return;
    teardownPopupReceiver();
    popupOpenerAtInit = null;
    return;
  }
  let closed = false;
  try { closed = opener.closed; } catch { closed = true; }
  if (closed) teardownPopupReceiver();
}

// 卸载时处理全部启动连接（尽力通知）；调用方负责在途页面逻辑。
export function teardownAllLaunchedApps() {
  for (const handle of [...launchedApps.keys()]) teardownLaunchedApp(handle);
}

// popup 单例 Receiver 的运行期清理：后台重启等场景下旧绑定与授权一律失效，
// 由用户重新登录或从钱包重新打开应用建立新连接，不沿用旧映射；该连接尚未批准的后台待办一并取消。
export function teardownPopupReceiver({ notify = true } = {}) {
  if (!receiver) return;
  const inflight = inflightByReceiver.get(receiver);
  if (inflight) {
    for (const entry of inflight.values()) {
      try { entry.abort.abort(); } catch { /* ignore */ }
    }
  }
  inflightByReceiver.delete(receiver);
  endConnectionsForReceiver(receiver);
  authzByReceiver.delete(receiver);
  dropPendingForReceiver(receiver);
  try {
    if (notify && window.opener && !window.opener.closed) receiver.sendClosing(window.opener);
  } catch { /* ignore */ }
  try { receiver.clear(); } catch { /* ignore */ }
}

async function handleCancel(recv, cancelled) {
  const inflight = inflightByReceiver.get(recv);
  const inf = inflight?.get(cancelled.id);
  if (inf) {
    try { inf.abort.abort(); } catch { /* ignore */ }
    inflight.delete(cancelled.id);
  }
  // 取消只作用于同一连接的待审批；同源他连接的审批不受影响。
  const found = [...pendingApproval.entries()].find(([, p]) => p.reqId === cancelled.id && p.receiver === recv);
  if (found) {
    const [approvalId] = found;
    try {
      const c = await getClient();
      // 由后台 Decide 原子决定取消/批准谁先到；成功后才删除本地映射。
      await c.call(undefined, 'connect.approvals.decide', { approvalId, decision: 'cancel' });
      pendingApproval.delete(approvalId);
    } catch (e) {
      // 审批已不存在（已执行/已清理）时可安全丢弃本地映射；其他错误保留，
      // 避免本地认为已取消而后台待办仍可批准。
      if (e?.code === 'NOT_FOUND') pendingApproval.delete(approvalId);
    } finally {
      // 回收 Receiver 的在途上下文；App 已中止本地等待，结果帧被忽略。
      try { recv.replyError(cancelled, { code: 'user_rejected', message: 'App 已取消请求' }); } catch { /* ignore */ }
    }
  }
}

export async function initConnectReceiver(onApproval) {
  if (receiver) return receiver;
  receiver = new KeymasterConnectReceiver({
    // 宿主提供 peer 来源策略：popup 由 opener 识别；无 opener 时拒绝外来窗口。
    peer: () => (window.opener ? { mode: 'popup', source: window.opener } : { mode: 'popup', source: null }),
    // 世代快照来自后台实例标识；后台重启后旧授权/绑定失效，需重新登录。
    lifecycle: receiverLifecycle,
    // 首次建立连接时读取真实钱包身份；不得从请求参数取值。
    identity: receiverIdentity,
    send: receiverSend,
    onMessageSent: makeActivityReporter(),
  });
  window.addEventListener('message', async (ev) => {
    const msg = { source: ev.source, origin: ev.origin, data: ev.data, userActivation: ev.userActivation ? { isActive: ev.userActivation.isActive === true } : null };
    if (msg.data?.v === 1 && msg.data.type === 'client_unloaded' && typeof msg.data.bindingId === 'string') {
      for (const [handle, app] of launchedApps) {
        const source = app.holder.getSource();
        if ((!ev.source || ev.source === source) && source && app.receiver.matchesBinding(source, ev.origin, msg.data.bindingId)) teardownLaunchedApp(handle, { notify: false });
      }
      if (receiver && window.opener && (!ev.source || ev.source === window.opener) && receiver.matchesBinding(window.opener, ev.origin, msg.data.bindingId)) teardownPopupReceiver({ notify: false });
      return;
    }

    // popup（Demo 主动打开钱包）：保持原有语义，与启动应用互不干扰。
    try {
      if (receiver.isAllowedPeer(msg)) {
        const cancelled = receiver.acceptCancel(msg);
        if (cancelled) {
          await handleCancel(receiver, cancelled);
          return;
        }
        let req = null;
        try {
          req = await receiver.accept(msg);
        } catch {
          // 解析/校验失败：按官方语义忽略首条非法请求，不回复。
          return;
        }
        if (!req) return;
        handleRequest(req, receiver).catch((e) => {
          try {
            receiver.replyError(req, { code: 'internal_error', message: String(e?.message || e) });
          } catch { /* ignore */ }
          inflightByReceiver.get(receiver)?.delete(req.id);
        });
        return;
      }
    } catch {
      return;
    }
    // 钱包主动启动的应用（窗口/iframe）：按登记的精确来源逐个匹配；
    // 首个来源命中的 Receiver 独占处理，避免重复执行。
    for (const app of launchedApps.values()) {
      let allowed = false;
      try { allowed = app.receiver.isAllowedPeer(msg); } catch { allowed = false; }
      if (!allowed) continue;
      try {
        // appView 首条合法 ready 认领来源；无效版本和外来窗口不改变绑定。
        try { app.receiver.acceptReady(msg); } catch { /* ignore */ }
        const cancelled = app.receiver.acceptCancel(msg);
        if (cancelled) {
          await handleCancel(app.receiver, cancelled);
          return;
        }
        let req = null;
        try {
          req = await app.receiver.accept(msg);
        } catch {
          return;
        }
        if (!req) return;
        handleRequest(req, app.receiver).catch((e) => {
          try {
            app.receiver.replyError(req, { code: 'internal_error', message: String(e?.message || e) });
          } catch { /* ignore */ }
          inflightByReceiver.get(app.receiver)?.delete(req.id);
        });
      } catch { /* ignore */ }
      return;
    }
  });
  return receiver;
}

function sdkError(method, perr) {
  if (method === 'apps.launch') {
    const message = perr?.message || '';
    for (const code of ['apps_launch_no_seller', 'apps_launch_invalid_manifest', 'apps_launch_gesture_required', 'apps_launch_unavailable', 'app_version_downgrade']) {
      if (message.includes(code)) return { code, message };
    }
    if (perr?.code === 'BAD_REQUEST') return { code: 'invalid_request', message };
    return { code: 'internal_error', message };
  }
  const code = perr?.code || 'internal_error';
  const message = perr?.message || 'Internal error';
  // 授权本身失效（非业务对象缺失）：统一回 authorization_expired，调用方按恢复语义处理。
  if ((code === 'NOT_FOUND' || code === 'BAD_REQUEST') && message.includes('授权')) {
    return { code: 'authorization_expired', message };
  }
  if (method === 'domain.profiles' || method === 'domain.get_public_key') {
    switch (code) {
      case 'invalid_name':
      case 'name_not_found':
      case 'domain_service_not_configured':
      case 'domain_service_unavailable':
      case 'domain_network_mismatch':
        return { code, message };
    }
  }
  if (method.startsWith('cipher.')) {
    if (code === 'BAD_REQUEST' && message === 'Decrypt failed') return { code: 'decrypt_failed', message };
    switch (code) {
      case 'BAD_REQUEST': return { code: 'invalid_request', message };
      case 'LOCKED': return { code: 'active_key_unavailable', message };
      case 'NOT_INITIALIZED': return { code: 'internal_error', message };
      case 'FORBIDDEN': return { code: 'unsupported_scope', message };
      case 'NOT_FOUND': return { code: 'internal_error', message };
      default: return { code: 'internal_error', message };
    }
  }
  if (method === 'identity.get' || method === 'intent.sign') {
    switch (code) {
      case 'BAD_REQUEST': return { code: 'invalid_request', message };
      case 'NOT_FOUND': return { code: 'invalid_request', message };
      case 'FORBIDDEN': return { code: 'unsupported_scope', message };
      case 'LOCKED': return { code: 'active_key_unavailable', message };
      default: return { code: 'internal_error', message };
    }
  }
  if (method === 'msfile.import') {
    switch (code) {
      case 'STATE_CONFLICT': return { code: 'msfile_already_exists', message };
      case 'BAD_REQUEST': return { code: 'invalid_request', message };
      default: return { code: 'internal_error', message };
    }
  }
  if (method === 'payment.pay' || method === 'payment.status') {
    switch (code) {
      case 'BAD_REQUEST': return { code: 'invalid_request', message };
      case 'NOT_FOUND':
        return method === 'payment.status'
          ? { code: 'payment_not_found', message }
          : { code: 'invalid_request', message };
      case 'FORBIDDEN': return { code: 'unsupported_scope', message };
      case 'LOCKED': return { code: 'active_key_unavailable', message };
      case 'STATE_CONFLICT':
        if (message.includes('内容不同')) return { code: 'id_conflict', message };
        if (message.includes('过多')) return { code: 'payment_pending_limit', message };
        return { code: 'id_conflict', message };
      default: return { code: 'internal_error', message };
    }
  }
  switch (code) {
    case 'BAD_REQUEST': return { code: 'invalid_request', message };
    case 'NOT_FOUND': return { code: 'invalid_request', message };
    case 'FORBIDDEN': return { code: 'unsupported_scope', message };
    default: return { code: 'internal_error', message };
  }
}

function isEstablishing(method) {
  return method === 'connect.login';
}

async function handleRequest(req, recv) {
  const abort = new AbortController();
  inflightOf(recv).set(req.id, { abort });
  // 永久操作 ID 在首次 exec 前由宿主生成并绑定到 Receiver 请求上下文，
  // 成功、失败、拒绝、取消共用同一个 ID；回执回传据此精确关联。
  const webActivityOperationId = crypto.randomUUID();
  activityOps.set(req, webActivityOperationId);
  const signal = abort.signal;
  try {
    const client = await getClient();
    const method = req.method;
    const sandboxHolder = sandboxInfoForReceiver(recv);
    const origin = sandboxHolder ? sandboxHolder.aud : req.origin;
    const params = { ...(req.params || {}) };

    if (isEstablishing(method)) {
      if ('appIdentity' in params) {
        recv.replyError(req, { code: 'invalid_request', message: 'App 身份字段已删除' });
        return;
      }
      // 钱包启动登录的令牌必须属于本次启动窗口的 Receiver；错配不转发后台、
      // 不消费令牌，正确窗口仍可凭原令牌完成登录。
      if (method === 'connect.login' && 'launchToken' in params && launchTokenByReceiver.get(recv) !== params.launchToken) {
        recv.replyError(req, { code: 'invalid_request', message: '启动令牌与启动窗口不匹配' });
        return;
      }
      const raw = await client.callWithBinary({ signal }, 'connect.request.exec', {
        method, params, origin, requestId: req.id,
        ...(sandboxHolder ? { sandboxInstanceId: sandboxHolder.sandboxInstanceId } : {}),
      }, activityRequestAttachment(req, webActivityOperationId));
      const res = raw?.result ?? raw;
      if (res && res.approvalId) {
        pendingApproval.set(res.approvalId, { approvalId: res.approvalId, ctx: req, method, origin, reqId: req.id, receiver: recv });
        await pumpPendingApprovals(res.approvalId);
      } else if (res) {
        // 钱包启动登录直接返回授权结果（发起即授权，不经审批），只绑定本次连接；
        // 普通登录经审批认领后同样绑定对应 Receiver。旧连接不得借新连接的授权执行业务。
        // 已验证 App 公钥由后台随回执提供，用于维护本地视图状态；
        // 内部字段在发给 App 的公开回执前移除。
        if (req.method === 'connect.login' && res.authorizationId) { authzOf(recv).set(origin, res.authorizationId); if (res.appPublicKeyHex) appKeys.set(recv, res.appPublicKeyHex); }
        recv.replyResult(req, toSdkResult(method, res, raw.binaries || {}));
      }
      return;
    }

    if (method === 'connect.logout') {
      // 退出只撤销该连接实际持有的授权：按 Receiver 查本连接的授权引用，
      // 不得按 origin 全局查找而撤销他连接的授权。
      const authorizationId = authzOf(recv).get(origin);
      if (!authorizationId) {
        recv.replyError(req, { code: 'invalid_request', message: '无有效授权' });
        return;
      }
      const rawLogout = await client.callWithBinary({ signal }, 'connect.request.exec', { method, origin, authorizationId, requestId: req.id }, activityRequestAttachment(req, webActivityOperationId));
      const res = rawLogout?.result ?? rawLogout;
      authzOf(recv).delete(origin);
      recv.replyResult(req, res);
      return;
    }

    // 其余业务方法：必须持有本连接的有效授权（登录时按连接绑定），不接受裸 proof；
    // 旧连接的已失效授权在此被拒绝，不能借新连接的授权继续执行业务。
    const authorizationId = authzOf(recv).get(origin);
    if (!authorizationId) {
      const code = 'identity_required';
      recv.replyError(req, { code, message: '需要先登录授权' });
      return;
    }

    // 提取二进制附件（BinaryField 转为 WS 二进制帧），JSON 参数中移除原始字节。
    const attachments = {};
    const takeBinary = (holder, key, name) => {
      const b = bytesOf(holder?.[key]);
      if (b) {
        attachments[name] = b instanceof Uint8Array ? b : new Uint8Array(b);
        delete holder[key];
      }
      return b;
    };
    if (method === 'apps.launch') {
      takeBinary(params, 'manifest', 'manifest');
    } else if (method === 'cipher.encrypt') {
      takeBinary(params, 'content', 'content');
    } else if (method === 'cipher.decrypt') {
      takeBinary(params, 'nonce', 'nonce');
      takeBinary(params, 'cipherbytes', 'cipherbytes');
    } else if (method === 'intent.sign') {
      takeBinary(params, 'content', 'content');
    } else if (method === 'msfile.import') {
      takeBinary(params, 'content', 'content');
    }

    Object.assign(attachments, activityRequestAttachment(req, webActivityOperationId));
    const execParams = { method, params, origin, authorizationId, requestId: req.id,
      ...(sandboxHolder ? { sandboxInstanceId: sandboxHolder.sandboxInstanceId } : {}),
      ...(method === 'apps.launch' && req.userActivation ? { userActivationActive: req.userActivation.isActive === true } : {}),
    };
    // 始终经 callWithBinary：服务端可能在响应中附带二进制（get/decrypt），
    // 普通 call 会丢弃这些附件并导致后续转换失败。
    const raw = await client.callWithBinary({ signal }, 'connect.request.exec', execParams, attachments);
    // payment.pay 冻结后返回 approvalId，需经用户批准后认领执行；其他业务直接返回结果。
    if (raw && raw.result && raw.result.approvalId) {
      traceApproval("queued", { method });
      pendingApproval.set(raw.result.approvalId, { approvalId: raw.result.approvalId, ctx: req, method, origin, reqId: req.id, receiver: recv });
      // 后台的审批事件可能先于请求响应到达；登记映射后再认领一次，避免漏掉
      // 在登记前已经批准的终态。仍由后台决定是否可执行，不自动批准。
      await pumpPendingApprovals(raw.result.approvalId);
      return;
    }
    if (method === 'domain.profiles') {
      const data = bytesOf(raw.binaries?.profiles);
      if (!data) throw new Error('后台未返回域名资料');
      const stream = new Blob([data]).stream().pipeThrough(new DecompressionStream('gzip'));
      const profiles = await new Response(stream).json();
      recv.replyResult(req, profiles);
    } else {
      if (method === 'apps.launch' && raw.result?.sandboxInstanceId) {
        const instanceId = raw.result.sandboxInstanceId;
        const appPublicKeyHex = raw.result.appPublicKeyHex;
        const manifestSeedHashHex = raw.result.manifestSeedHashHex;
        delete raw.result.sandboxInstanceId;
        // 工作区未接管时只回收本次首次准备的实例，绝不撤销其他页面的运行实例。
        const releaseUnhosted = async () => {
          if (raw.result.status !== 'launched') return;
          await client.call(undefined, 'connect.files.abort', { instanceId }).catch(error => {
            if (import.meta.env.DEV) console.debug('[connect] sandbox abort failed', error?.name);
          });
        };
        if (!sandboxInstanceHandler) {
          await releaseUnhosted();
          recv.replyError(req, { code: 'apps_launch_unavailable', message: 'No workspace available to host the sandbox' });
          return;
        }
        try {
          const outcome = await sandboxInstanceHandler({ instanceId, appPublicKeyHex, manifestSeedHashHex });
          // 宿主必须返回明确的 launched/focused；未知结果不默认成功。
          if (outcome?.status === 'focused') raw.result.status = 'focused';
          else if (outcome?.status === 'launched') raw.result.status = 'launched';
          else {
            await releaseUnhosted();
            recv.replyError(req, { code: 'apps_launch_unavailable', message: 'Sandbox launch did not complete' });
            return;
          }
        } catch (e) {
          await releaseUnhosted();
          const code = e && typeof e.code === 'string' && e.code.startsWith('apps_') ? e.code : 'apps_launch_unavailable';
          recv.replyError(req, { code, message: String(e?.message || e) });
          return;
        }
      }
      recv.replyResult(req, toSdkResult(method, raw.result, raw.binaries || {}));
    }
  } catch (e) {
    if (signal.aborted) return;
    const perr = e?.code && e?.message ? { code: e.code, message: e.message } : null;
    const method = req.method || '';
    if (perr && (perr.code === 'LOCKED' || perr.code === 'STOPPING' || perr.code === 'NOT_INITIALIZED' || perr.code === 'VERSION_MISMATCH')) {
      recv.replyError(req, sdkError(method, perr));
    } else if (e instanceof Error && e.name === 'TransportError') {
      recv.replyError(req, { code: 'internal_error', message: '后台连接失败' });
    } else if (perr) {
      recv.replyError(req, sdkError(method, perr));
    } else {
      recv.replyError(req, { code: 'internal_error', message: String(e?.message || e) });
    }
  } finally {
    inflightByReceiver.get(recv)?.delete(req.id);
  }
}

function toSdkResult(method, result, binaries) {
  const bf = (name, mime) => {
    const b = binaries[name];
    if (!b) return undefined;
    return toBinaryField(b, mime);
  };
  switch (method) {
    case 'cipher.encrypt': {
      const nonce = bf('nonce');
      const cipherbytes = bf('cipherbytes');
      if (!nonce || !cipherbytes) throw new Error('后台未返回密文');
      return { nonce, cipherbytes };
    }
    case 'cipher.decrypt': {
      const content = bf('content');
      if (!content) throw new Error('后台未返回明文');
      return { content, contentType: result.contentType || '' };
    }
    case 'identity.get': {
      const identityEnvelope = bf('identityEnvelope', 'application/cbor');
      const signature = bf('signature');
      const subjectBytes = binaries['subject'];
      if (!identityEnvelope || !signature || !subjectBytes) throw new Error('后台未返回身份凭证');
      return {
        identityEnvelope,
        signature,
        subject: { publicKey: toBinaryField(subjectBytes instanceof Uint8Array ? subjectBytes : new Uint8Array(subjectBytes)) },
        resolvedClaims: result.resolvedClaims || {},
      };
    }
    case 'intent.sign': {
      const signedEnvelope = bf('signedEnvelope', 'application/cbor');
      const signature = bf('signature');
      if (!signedEnvelope || !signature) throw new Error('后台未返回意图签名');
      return { signedEnvelope, signature };
    }
    case 'connect.login': {
      const loginEnvelope = bf('loginEnvelope', 'application/cbor');
      const loginSignature = bf('loginSignature');
      const loginProof = loginEnvelope && loginSignature ? { envelope: loginEnvelope, signature: loginSignature } : undefined;
      return {
        authorizationId: result.authorizationId,
        networkIdentity: result.networkIdentity,
        resolvedClaims: result.resolvedClaims || {},
        resolvedAt: result.resolvedAt,
        ...(loginProof ? { loginProof } : {}),
      };
    }
    default:
      return result;
  }
}

// 审批面板只提交决定，不承担原请求窗口的结果回传职责。
// 任意钱包页面均可调用；原请求窗口订阅后台 connect 事件后复核 Receiver 上下文再认领执行。
export async function decideApproval(approvalId, decision, grantAuto) {
  const client = await getClient();
  const params = grantAuto === undefined ? { approvalId, decision } : { approvalId, decision, grantAuto };
  const res = await client.call(undefined, 'connect.approvals.decide', params);
  // 本页若恰好持有原请求，触发一次认领泵；多页同时批准仅后台条件转换保证执行一次。
  try { await pumpPendingApprovals(approvalId); } catch { /* 事件会再次触发 */ }
  return res;
}

// 原请求窗口的认领泵：由后台事件触发（重连后读完整快照再触发），复核原 Receiver 上下文后认领执行并回复 App。
// 审批面板不直接回复；本函数仅处理本页 pendingApproval 持有项。
const approvalClaims = new Map(); // approvalId -> 当前认领任务；不同审批彼此独立。

/** 每个审批独立防重；指定 ID 的调用只等待自己的结果，事件则并行推动全部待办。 */
export function pumpPendingApprovals(onlyApprovalId) {
  const jobs = [];
  const entries = onlyApprovalId === undefined
    ? [...pendingApproval.entries()]
    : pendingApproval.has(onlyApprovalId) ? [[onlyApprovalId, pendingApproval.get(onlyApprovalId)]] : [];
  for (const [approvalId, entry] of entries) {
    const active = approvalClaims.get(approvalId);
    if (active) {
      active.requested = true;
      if (onlyApprovalId !== undefined) jobs.push(active.promise);
      continue;
    }
    const task = { requested: false, promise: null };
    // 先登记再异步认领，后台事件不能在同一 ID 上开启第二个执行任务。
    approvalClaims.set(approvalId, task);
    task.promise = (async () => {
      try {
        do {
          task.requested = false;
          await claimPendingApproval(approvalId, entry);
        } while (task.requested && pendingApproval.get(approvalId) === entry);
      } finally {
        if (approvalClaims.get(approvalId) === task) approvalClaims.delete(approvalId);
      }
    })();
    jobs.push(task.promise);
  }
  return Promise.all(jobs);
}

/** 只认领原待办对象；跨异步边界后也不得回复已被撤下或替换的请求。 */
async function claimPendingApproval(approvalId, entry) {
  let client = null;
  try { client = await getClient(); } catch { return; }
  if (pendingApproval.get(approvalId) !== entry) return;
  // 上下文失效：原窗口关闭、来源窗口关闭或 Receiver 已 teardown。
  // 后台终结未认领申请（付款释放确定未提交冻结）；本页丢弃映射并尽力通知 App。
  traceApproval("claim.start", { method: entry.method, alive: isContextAlive(entry) });
  if (!isContextAlive(entry)) {
    try { await client.call(undefined, 'connect.approvals.decide', { approvalId, decision: 'cancel' }); } catch { /* Backend keeps its terminal state. */ }
    if (pendingApproval.get(approvalId) !== entry) return;
    pendingApproval.delete(approvalId);
    try { entry.receiver.replyError(entry.ctx, { code: 'user_rejected', message: '连接已失效' }); } catch { /* ignore */ }
    return;
  }
  let exec = null;
  try {
    exec = await client.callWithBinary(undefined, 'connect.request.exec', { approvalId }, {});
  } catch (e) {
    if (pendingApproval.get(approvalId) !== entry) return;
    const code = e?.code;
    // 仅两种情况保留映射等待下次事件：传输故障（无错误码）与另一页正在执行。
    // 后台已缓存业务终态并会重复返回同一失败，保留只会导致 Demo 一直等到超时。
    if (!code || (code === 'STATE_CONFLICT' && String(e?.message || '').includes('正在执行'))) {
      return;
    }
    pendingApproval.delete(approvalId);
    try { entry.receiver.replyError(entry.ctx, sdkError(entry.method, e)); } catch { /* ignore */ }
    return;
  }
  if (pendingApproval.get(approvalId) !== entry) return;
  traceApproval("claim.result", { method: entry.method, status: exec?.result?.status, binaries: Object.keys(exec?.binaries || {}) });
  if (!exec || !exec.result) return;
  // 状态响应（{approvalId, status}）与业务结果区分：仅状态响应含 approvalId。
  // 成功业务结果（授权/付款/身份/意图/加解密）均不含 approvalId 字段。
  if (exec.result && typeof exec.result.approvalId === 'string' && typeof exec.result.status === 'string') {
    const st = exec.result.status;
    if (st !== 'approved' && st !== 'pending') {
      pendingApproval.delete(approvalId);
      try {
        if (st === 'rejected') entry.receiver.replyError(entry.ctx, { code: 'user_rejected', message: '用户拒绝' });
        else entry.receiver.replyError(entry.ctx, { code: 'user_rejected', message: '请求已取消' });
      } catch { /* ignore */ }
    }
    return;
  }
  pendingApproval.delete(approvalId);
  try {
    traceApproval("reply.start", { method: entry.method });
    // 已验证 App 公钥由后台随回执提供，用于维护本地视图状态；
    // 内部字段在发给 App 的公开回执前移除。
    const verifiedAppKey = exec.result?.appPublicKeyHex;
    delete exec.result?.appPublicKeyHex;
    entry.receiver.replyResult(entry.ctx, toSdkResult(entry.method, exec.result, exec.binaries || {}));
    if (entry.method === 'connect.login') {
      const authorizationId = exec.result?.authorizationId;
      if (authorizationId) { authzOf(entry.receiver).set(entry.origin, authorizationId); appKeys.set(entry.receiver, verifiedAppKey); }
    }
  } catch (error) {
    traceApproval("reply.failed", { method: entry.method, code: error?.code, name: error?.name });
    // 转换或发送失败也要结束原请求，不能删掉映射后让 App 永久等待。
    try { entry.receiver.replyError(entry.ctx, { code: 'internal_error', message: 'Approval result could not be delivered' }); } catch { /* 对端已关闭时尽力回复。 */ }
  }
}

export function noteConnected(instanceId) {
  const next = instanceId || '';
  // 后台重启导致运行代际变化：旧授权整体失效；通知各启动方并丢弃旧连接上下文
  // （含 popup 单例），旧启动上下文不得继续建立连接，由用户重新启动或重新登录。
  if (cachedGeneration && next && next !== cachedGeneration) {
    teardownAllLaunchedApps();
    teardownPopupReceiver();
  }
  cachedGeneration = next;
}
