import React, { createContext, useCallback, useContext, useEffect, useRef, useState } from 'react';
import { getClient, getInstanceId } from './client.js';
import { watchTopics } from './subscribe.js';
import { bindLaunchToken, focusConnectedOpener, issueLaunchToken, registerLaunchedApp, registerSandboxApp, attachSandboxPort, setSandboxInstanceHandler, teardownLaunchedApp, launchedAppState } from './connect.js';
import { sandboxLoaderDocument, sandboxCarrierInitMessage } from 'keymaster-sandbox';
import { seedOfBytes } from 'app-manifest-protocol';

export const ApplicationWorkspace = createContext(null);
/** 所有入口使用同一个启动和视图生命周期。 */
export function useApplicationWorkspace() { return useContext(ApplicationWorkspace); }

/** 内嵌视图由工作区持有；切换只隐藏，不移动或重建 iframe，避免重放一次性令牌。 */
export function useWorkspace({ status, info, conn }) {
  const outletRef = useRef(null);
  const focusChannel = useRef(null);
  const registry = useRef(new Map());
  const [views, setViews] = useState([]);
  const [active, setActive] = useState(null);
  const [mode, setMode] = useState(null);
  const [settingsError, setSettingsError] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const launching = useRef(new Map());
  const urlViewSeq = useRef(0);
  const generation = useRef(0);
  const ready = conn === 'connected' && !!status?.initialized && !(info?.locked ?? status?.locked);
  const runtimeRef = useRef({});
  runtimeRef.current = { ready, instance: getInstanceId() };

  /** 发布只含展示资料的快照，不把令牌或 Receiver 暴露给菜单。 */
  const publish = useCallback(() => setViews([...registry.current.values()].map(({ id, title, mode }) => ({ id, title, mode }))), []);
  /** 先撤回传输权威，再销毁浏览上下文；关闭视图不撤销持久授权。 */
  const close = useCallback((id) => {
    const view = registry.current.get(id);
    if (!view) return;
    registry.current.delete(id);
    // 统一取消：终结全部等待（引导页/文件 ACK/入口信号），关闭文件端口，
    // 使正在进行的启动任务必然落定为失败，不再永久占位。
    view.closed = true;
    if (view.listTimer) { clearTimeout(view.listTimer); view.listTimer = null; }
    const abortError = new Error('Application launch cancelled');
    for (const [, pending] of view.pendingAcks || []) pending.reject(abortError);
    view.pendingAcks?.clear();
    view.rejectList?.(abortError);
    view.rejectEntry?.(abortError);
    try { view.port?.close(); } catch { /* 端口已关 */ }
    if (import.meta.env.DEV) console.debug("[workspace] application closed", { origin: id, mode: view.mode });
    if (view.loaderListener) window.removeEventListener('message', view.loaderListener);
    if (view.navigationListener) window.removeEventListener('message', view.navigationListener);
    if (view.handle) teardownLaunchedApp(view.handle);
    if (view.sandboxInstanceId) { getClient().then(c => c.call(undefined, 'connect.files.abort', { instanceId: view.sandboxInstanceId })).catch(() => {}); }
    view.frame?.remove();
    if (view.child && !view.child.closed) view.child.close();
    setActive(current => current === id ? null : current);
    publish();
  }, [publish]);
  const select = useCallback((id) => {
    const view = registry.current.get(id);
    if (view?.mode === 'popup') { view.child.focus(); return; }
    setActive(id);
  }, []);
  useEffect(() => {
    for (const view of registry.current.values()) if (view.frame) view.frame.hidden = view.id !== active;
  }, [active, views]);
  useEffect(() => {
    if (conn !== 'connected' || !status?.initialized) return;
    let disposed = false;
    const load = async () => {
      try {
        const settings = await (await getClient()).getSettings();
        if (disposed) return;
        if (!['iframe', 'popup'].includes(settings.applicationOpenMode)) throw new Error('Application settings unavailable');
        setMode(settings.applicationOpenMode); setSettingsError('');
      } catch (cause) { if (!disposed) { setMode(null); setSettingsError(String(cause.message || cause)); } }
    };
    load();
    const stop = watchTopics(['settings'], load);
    return () => { disposed = true; stop(); };
  }, [conn, status?.initialized]);
  const instance = getInstanceId();
  useEffect(() => {
    // 后台代际变化不能把旧启动接到新钱包；URL 页面沿用原有生命周期。
    generation.current++;

    for (const id of [...registry.current.keys()]) close(id);
  }, [instance, close]);
  useEffect(() => {
    if (!ready) {
      generation.current++;
      // 后台会在工作区传输结束时释放实例，不保留失去宿主的沙箱。
      for (const view of registry.current.values()) if (view.sandboxInstanceId) close(view.id);
    }
  }, [ready, close]);
  useEffect(() => {
    if (!ready || typeof BroadcastChannel === 'undefined') return;
    const channel = new BroadcastChannel('keymaster-files-focus');
    focusChannel.current = channel;
    channel.onmessage = ({ data }) => {
      if (!data?.instanceId) return;
      for (const view of registry.current.values()) {
        if (view.sandboxInstanceId === data.instanceId) {
          select(view.id);
          window.focus();
          break;
        }
      }
    };
    return () => { channel.close(); focusChannel.current = null; };
  }, [ready, select]);
  useEffect(() => {
    const sweep = setInterval(() => {
      for (const view of registry.current.values()) if (view.child?.closed) close(view.id);
    }, 1000);
    const release = () => {
      generation.current++;
      for (const id of [...registry.current.keys()]) close(id);
    };
    window.addEventListener('pagehide', release);
    return () => { clearInterval(sweep); window.removeEventListener('pagehide', release); release(); };
  }, [close]);

  useEffect(() => watchTopics(['connect'], async () => {
    // 未初始化/锁定不查询应用中心：初始化前仅允许状态读取、创建/导入、订阅与只读诊断。
    if (conn !== 'connected' || !status?.initialized || (info?.locked ?? status?.locked)) return;
    const current = generation.current;
    const result = await (await getClient()).call(undefined, 'connect.apps.list', {});
    if (current !== generation.current) return;
    const ids = new Set((result.connections || []).map(item => item.authId));
    // Files 的生命周期由沙箱持有，登出仅撤销业务授权。
    for (const view of registry.current.values()) {
      if (view.sandboxInstanceId) continue;
      const state = launchedAppState(view.handle);
      if (state.authorizationIds?.length && !state.authorizationIds.some(id => ids.has(id))) close(view.id);
    }
  }), [close, conn, status?.initialized, info?.locked, status?.locked]);
  /** 经已验证实例分片取回完整文件（单片走二进制附件）。 */
  const fetchSandboxResource = async (instanceId, resource) => {
    const client = await getClient();
    const parts = [];
    let offset = 0;
    for (;;) {
      const raw = await client.callWithBinary(undefined, 'connect.files.chunk', { instanceId, seedHashHex: resource.seedHashHex, offset });
      const result = raw?.result || {};
      const content = raw?.binaries?.content;
      if (!content) throw new Error('启动资源分片缺失');
      const bytes = content instanceof Uint8Array ? content : new Uint8Array(content);
      parts.push(bytes);
      offset = result.nextOffset ?? offset + bytes.length;
      if (result.complete || offset >= resource.size) break;
      if (!bytes.length) break;
    }
    const out = new Uint8Array(parts.reduce((n, b) => n + b.length, 0));
    let at = 0;
    for (const part of parts) { out.set(part, at); at += part.length; }
    return out;
  };

  /** 建立 Files 沙箱视图：承载页初始化 -> 引导页就绪 -> 文件端口传文件 -> 业务端口绑定 -> 入口运行信号后 finish 提交。 */
  const launchSandboxView = async (target, assertCurrent) => {
    const client = await getClient();
    const prepRaw = target.sandboxInstanceId
      ? await client.call(undefined, 'connect.files.prepare', { instanceId: target.sandboxInstanceId })
      : target.manifestBytes
        ? await client.callWithBinary(undefined, 'connect.files.prepare', {}, { manifest: target.manifestBytes instanceof Uint8Array ? target.manifestBytes : new Uint8Array(target.manifestBytes) })
        : await client.call(undefined, 'connect.files.prepare', { manifestSeedHashHex: target.manifestSeedHashHex });
    const prepared = prepRaw?.result || prepRaw;
    if (!prepared?.instanceId) throw new Error('沙箱实例准备失败');
    const appKey = prepared.appPublicKeyHex || target.expectedAppPublicKeyHex;
    const id = `files:${prepared.instanceId}`;
    // 单实例仲裁：同一实例已在运行或启动中时聚焦既有视图并等待其结果，
    // 绝不关闭它（close 会向后台中止同一实例）后重建。
    const existingView = [...registry.current.values()].find(v => v.sandboxInstanceId === prepared.instanceId) || registry.current.get(id);
    if (prepared.status === 'focused') {
      assertCurrent();
      // 后台确认实例已在运行：只聚焦原视图；本页没有原视图（另一工作区在运行）
      // 也绝不另建 iframe，直接返回 focused 结果。
      if (existingView?.sandboxInstanceId === prepared.instanceId) {
        select(existingView.id);
        if (existingView.launchPromise) await existingView.launchPromise;
        return { status: 'focused', view: existingView };
      }
      focusChannel.current?.postMessage({ instanceId: prepared.instanceId });
      return { status: 'focused', view: null };
    }
    if (existingView?.sandboxInstanceId === prepared.instanceId && existingView.launchPromise) {
      select(existingView.id);
      await existingView.launchPromise;
      return { status: 'focused', view: existingView };
    }
    if (!prepared.token || prepared.status !== 'prepared') throw new Error('未取得沙箱创建资格');
    try {
      assertCurrent();
      if (!outletRef.current?.isConnected) throw new Error('Application workspace unavailable');
      return await mountSandbox(client, prepared, target, assertCurrent, id, appKey);
    } catch (error) {
      if (registry.current.get(id)?.sandboxInstanceId === prepared.instanceId) close(id);
      else await client.call(undefined, 'connect.files.abort', { instanceId: prepared.instanceId }).catch(() => {});
      throw error;
    }
  };

  const mountSandbox = async (client, prepared, target, assertCurrent, id, appKey) => {
    const frame = document.createElement('iframe');
    frame.title = prepared.name || target.title || appKey;
    frame.className = 'workspace-app-frame';
    frame.dataset.testid = target.testId || 'sandbox-app-frame';
    frame.setAttribute('src', '/sandbox-carrier.html');
    frame.referrerPolicy = 'no-referrer';
    outletRef.current.append(frame);
    const source = frame.contentWindow;
    if (!source) { frame.remove(); throw new Error('Sandbox browsing context unavailable'); }
    let resolveEntry; let rejectEntry;
    const entryReady = new Promise((resolve, reject) => { resolveEntry = resolve; rejectEntry = reject; });
    entryReady.catch(() => undefined);
    const view = { id, expected: appKey, title: prepared.name || target.title || appKey, mode: 'iframe', frame, child: null, sandboxInstanceId: prepared.instanceId, seed: prepared.manifestSeedHashHex || target.manifestSeedHashHex || '', pendingAcks: new Map(), port: null, closed: false, rejectEntry: null, rejectList: null, listTimer: null, launchPromise: null };
    view.rejectEntry = rejectEntry;
    registry.current.set(id, view);
    view.handle = registerSandboxApp({
      aud: `keymaster-app:${appKey.toLowerCase()}`,
      sandboxInstanceId: prepared.instanceId,
      getSource: () => source,
      onEntryLoaded: () => resolveEntry(),
      onEntryError: (message) => rejectEntry(new Error(`沙箱入口运行失败：${message}`)),
    });
    publish();
    setActive(id);
    let carrierInitSent = false;
    const sendCarrierInit = () => {
      if (carrierInitSent) return;
      carrierInitSent = true;
      const cfg = { token: prepared.token, generation: prepared.instanceId, entrySeedHashHex: prepared.entrySeedHashHex, expected: prepared.resources };
      source.postMessage(sandboxCarrierInitMessage(prepared.instanceId, cfg, sandboxLoaderDocument(cfg)), window.location.origin);
    };
    // 引导监听在交接后移除。导航失效通知与视图同寿命，不接受端口重绑。
    view.navigationListener = event => {
      const data = event.data;
      if (event.source === source && event.origin === window.location.origin &&
          data?.type === 'sandbox-navigation-blocked' && data.instanceId === prepared.instanceId &&
          data.generation === prepared.instanceId && registry.current.get(id) === view) close(id);
    };
    window.addEventListener('message', view.navigationListener);
    const done = (async () => {
      await new Promise((resolveList, rejectList) => {
        view.rejectList = rejectList;
        const timer = setTimeout(() => rejectList(new Error('沙箱引导页未就绪')), 30000);
        view.listTimer = timer;
        let listeningHandled = false;
        const onMessage = async (event) => {
          if (event.source !== source) return;
          const data = event.data || {};
          if (data.type === 'sandbox-carrier-ready' && event.origin === window.location.origin) { sendCarrierInit(); return; }
          if (data.type === 'sandbox-error' && data.instanceId === prepared.instanceId && event.origin === window.location.origin) {
            clearTimeout(timer);
            if (view.listTimer === timer) view.listTimer = null;
            window.removeEventListener('message', onMessage);
            rejectList(new Error(`沙箱装配失败：${data.message || ''}`));
            return;
          }
          if (data.type === 'sandbox-business-port' && data.instanceId === prepared.instanceId && data.generation === prepared.instanceId && event.origin === window.location.origin) {
            const port = event.ports?.[0];
            if (port) {
              attachSandboxPort(view.handle, port);
              // 业务端口绑定后窗口监听使命完成（入口信号走业务端口）；装配失败/关闭仍由 close() 清理。
              window.removeEventListener('message', onMessage);
              if (view.loaderListener === onMessage) view.loaderListener = null;
            }
            return;
          }
          if (data.type !== 'sandbox-listening' || data.instanceId !== prepared.instanceId || data.generation !== prepared.instanceId || event.origin !== window.location.origin) return;
          if (listeningHandled) return;
          listeningHandled = true;
          clearTimeout(timer);
          if (view.listTimer === timer) view.listTimer = null;
          try {
            assertCurrent();
            const channel = new MessageChannel();
            view.port = channel.port1;
            channel.port1.onmessage = (portEvent) => {
              const message = portEvent.data || {};
              if (message.type === 'keymaster-sandbox-file-ack' && typeof message.seedHashHex === 'string') {
                const ack = view.pendingAcks.get(message.seedHashHex);
                if (ack) { view.pendingAcks.delete(message.seedHashHex); ack.resolve(); }
              }
            };
            source.postMessage({ type: 'sandbox-start', instanceId: prepared.instanceId }, '*', [channel.port2]);
            const uniqueResources = [...new Map((prepared.resources || []).map((r) => [r.seedHashHex, r])).values()];
            for (const resource of uniqueResources) {
              assertCurrent();
              if (view.closed) throw new Error('Application launch cancelled');
              const bytes = await fetchSandboxResource(prepared.instanceId, resource);
              if (bytes.length !== resource.size) throw new Error('启动资源大小与应用单不一致');
              assertCurrent();
              if (view.closed) throw new Error('Application launch cancelled');
              await new Promise((resolveAck, rejectAck) => {
                view.pendingAcks.set(resource.seedHashHex, { resolve: resolveAck, reject: rejectAck });
                channel.port1.postMessage({ type: 'keymaster-sandbox-file', seedHashHex: resource.seedHashHex, mime: resource.mime, bytes: bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength) });
              });
            }
            resolveList();
          } catch (cause) { rejectList(cause); }
        };
        view.loaderListener = onMessage;
        window.addEventListener('message', onMessage);
      });
      assertCurrent();
      // 等待应用文档 load 信号（垫片经业务端口发出），再提交实例。
      await Promise.race([
        entryReady,
        new Promise((_, reject) => setTimeout(() => reject(new Error('沙箱入口未在时限内运行')), 60000)),
      ]);
      assertCurrent();
      await client.call(undefined, 'connect.files.finish', { instanceId: prepared.instanceId });
    })();
    view.launchPromise = done;
    // 承载页初始化：以承载页就绪消息为准（load 仅作同任务兜底，发送一次）。
    frame.addEventListener('load', sendCarrierInit, { once: true });
    await done;
    return { status: 'launched', view };
  };

  /** Files 由后台按公钥决定复用，URL 在认证阶段检查冲突。 */
  const requestLaunchInner = async target => {
    if (!ready || !mode) throw Object.assign(new Error('Application workspace unavailable'), { code: 'apps_launch_unavailable' });
    const expected = target.expectedAppPublicKeyHex?.toLowerCase();
    // 所有 Files 入口由 daemon 判断是否已经提交成功，避免准备中误报 focused。
    setError('');
    const request = { ...target, mode, instance, generation: generation.current };
    const assertCurrent = () => {
      if (!runtimeRef.current.ready || runtimeRef.current.instance !== request.instance || generation.current !== request.generation) throw new Error('Wallet runtime changed; open the application again');
    };
    let child = null, view = null;
    setBusy(true);
    try {
      assertCurrent();
      const reservePopup = () => {
        child = window.open('about:blank', '_blank');
        if (!child) throw new Error('请允许浏览器打开应用窗口。');
      };
      const isFiles = request.kind === 'files';
      if (isFiles) {
        const launched = await launchSandboxView(request, assertCurrent);
        return { status: launched?.status === 'focused' ? 'focused' : 'launched' };
      }
      // 外部运行连接预检：同公钥已在钱包外打开时不新开窗口，仅行内提示并聚焦持有该连接的 opener。
      if (expected) {
        const fresh = await (await getClient()).call(undefined, 'connect.apps.list', {});
        assertCurrent();
        const knownAuthIds = new Set();
        for (const view of registry.current.values()) {
          for (const id of launchedAppState(view.handle).authorizationIds || []) knownAuthIds.add(id);
        }
        const external = (fresh.connections || []).filter(item => !knownAuthIds.has(item.authId) && item.applicationKey?.toLowerCase() === expected);
        if (external.length) {
          focusConnectedOpener(external);
          setError('该应用已在钱包外打开，不能在钱包内重复打开。请先关闭外部页面，或继续在外部页面使用。');
          return { status: 'focused' };
        }
      }
      if (request.mode === 'popup' && !child) reservePopup();
      const prepared = request.prepare ? await request.prepare() : { url: request.url, recordId: request.recordId, expectedAppPublicKeyHex: expected };
      assertCurrent();
      const url = new URL(prepared.url);
      if (!['http:', 'https:'].includes(url.protocol) || url.origin === window.location.origin) throw new Error('应用需要独立的 HTTP 来源。');
      const appKey = prepared.expectedAppPublicKeyHex || expected;
      const baseId = prepared.recordId ? `record:${prepared.recordId}` : appKey ? `app:${appKey.toLowerCase()}` : `url:${url.href}`;
      const id = registry.current.has(baseId) ? `${baseId}:url:${++urlViewSeq.current}` : baseId;
      close(id);
      let frame = null;
      if (request.mode === 'iframe') {
        if (!outletRef.current?.isConnected) throw new Error('Application workspace unavailable');
        frame = document.createElement('iframe'); frame.title = request.title || url.host;
        frame.className = 'workspace-app-frame'; frame.dataset.testid = request.testId || 'application-frame';
        frame.setAttribute('sandbox', 'allow-scripts allow-same-origin allow-forms allow-downloads'); frame.referrerPolicy = 'no-referrer'; outletRef.current.append(frame);
      }
      view = { id, expected: appKey, url: url.href, title: request.title || url.host, mode: request.mode, frame, child };
      registry.current.set(id, view);
      const source = frame ? frame.contentWindow : child;
      if (!source) throw new Error('Application browsing context unavailable');
      view.handle = registerLaunchedApp({ origin: url.origin, getSource: () => source, kind: frame ? 'iframe' : 'window', child });
      publish();
      const issued = await issueLaunchToken(url.origin, prepared);
      assertCurrent();
      if (registry.current.get(id) !== view || source.closed) throw new Error('Application has closed');
      if (!issued?.launchToken) throw new Error('Launch token unavailable');
      bindLaunchToken(view.handle, issued.launchToken);
      url.searchParams.set('launchToken', issued.launchToken); url.searchParams.set('sessionWindowOrigin', window.location.origin); url.searchParams.set('mode', frame ? 'iframe' : 'appView');
      if (frame) { frame.src = url.href; setActive(id); } else child.location.replace(url.href);
      return { status: 'launched' };
    } catch (cause) {
      if (view && registry.current.get(view.id) === view) close(view.id); else if (child && !child.closed) child.close();
      setError(String(cause?.message || '').includes('已有相同应用在运行') ? '已有相同应用在运行，请先关闭后再试。' : '应用未能打开，请稍后重试。');
      if (import.meta.env.DEV) console.debug('[workspace] launch.failed', { name: cause?.name, message: '启动或部署准备失败' });
      // UI 已提示错误，但失败必须传回调用方：不得以空结果冒充 launched。
      throw cause;
    }
  };

  // 同键并发启动共享同一次结果（含失败），不提前向调用方报告成功。
  const requestLaunch = target => {
    // 请求合并只按请求自身标识，绝不用 App 公钥合并跨渠道请求（公钥是后台占用
    // 仲裁依据）：Files 按实例 ID 或完整应用单 Seed Hash，URL 按完整 URL。
    let launchKey = '';
    if (target.kind === 'files') {
      if (target.sandboxInstanceId) launchKey = `instance:${target.sandboxInstanceId}`;
      else if (target.manifestSeedHashHex) launchKey = `files:${target.manifestSeedHashHex.toLowerCase()}`;
      else if (target.manifestBytes) { try { launchKey = `files:${seedOfBytes(target.manifestBytes instanceof Uint8Array ? target.manifestBytes : new Uint8Array(target.manifestBytes)).seedHashHex}`; } catch { launchKey = ''; } }
    } else if (target.url) {
      try { launchKey = `url:${new URL(target.url).href}`; } catch { launchKey = ''; }
    }
    if (launchKey) {
      const inflight = launching.current.get(launchKey);
      if (inflight) return target.kind === 'files'
        ? inflight.then(() => ({ status: 'focused' }))
        : inflight;
    }
    const task = requestLaunchInner(target);
    if (launchKey) {
      launching.current.set(launchKey, task);
      const cleanup = () => {
        if (launching.current.get(launchKey) === task) launching.current.delete(launchKey);
        if (launching.current.size === 0) setBusy(false);
      };
      task.then(cleanup, cleanup);
    }
    return task;
  };

  const requestLaunchRef = useRef(requestLaunch);
  requestLaunchRef.current = requestLaunch;
  useEffect(() => {
    setSandboxInstanceHandler(({ instanceId, appPublicKeyHex, manifestSeedHashHex }) =>
      requestLaunchRef.current({ kind: 'files', sandboxInstanceId: instanceId, manifestSeedHashHex, expectedAppPublicKeyHex: appPublicKeyHex, title: '沙箱应用' }));
    return () => setSandboxInstanceHandler(null);
  }, []);

  return { views, active, select, close, requestLaunch, outletRef, busy, error, ready: ready && !!mode, mode, settingsError };
}

/** 标签使用普通按钮与明确的键盘导航；不依赖尚未普及的 focusgroup。 */
export function WorkspaceTabs({ workspace: w, title }) {
  const tabs = useRef(null);
  useEffect(() => {
    const selected = tabs.current?.querySelector('[role="tab"][aria-selected="true"]');
    if (selected) tabs.current.scrollLeft += selected.getBoundingClientRect().left < tabs.current.getBoundingClientRect().left
      ? selected.getBoundingClientRect().left - tabs.current.getBoundingClientRect().left
      : Math.max(0, selected.getBoundingClientRect().right - tabs.current.getBoundingClientRect().right);
  }, [w.active, w.views]);
  const onKeyDown = event => {
    const buttons = [...tabs.current.querySelectorAll('[role="tab"]')];
    const index = buttons.indexOf(document.activeElement);
    if (index < 0 || !['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return;
    event.preventDefault();
    const next = event.key === 'Home' ? 0 : event.key === 'End' ? buttons.length - 1 : (index + (event.key === 'ArrowLeft' ? -1 : 1) + buttons.length) % buttons.length;
    buttons[next].focus(); buttons[next].click();
  };
  return <div ref={tabs} className="workspace-tabs" role="tablist" aria-label="工作区标签" onKeyDown={onKeyDown}>
    <button id="internal-tab" type="button" role="tab" aria-selected={!w.active} tabIndex={!w.active ? 0 : -1} onClick={() => w.select(null)}>{title}</button>
    {w.views.filter(view => view.mode === 'iframe').map(view => <div className="workspace-tab-app" key={view.id}>
      <button id={`tab-${encodeURIComponent(view.id)}`} type="button" role="tab" aria-selected={w.active === view.id} tabIndex={w.active === view.id ? 0 : -1} onClick={() => w.select(view.id)}>{view.title}</button>
      <button type="button" className="workspace-close" aria-label={`关闭 ${view.title}`} onClick={() => w.close(view.id)}>×</button>
    </div>)}
  </div>;
}
