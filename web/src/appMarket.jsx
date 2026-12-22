import React, { useCallback, useEffect, useRef, useState } from 'react';
import { getClient } from './client.js';
import { watchTopics } from './subscribe.js';
import { useApplicationWorkspace } from './workspace.jsx';
import { launcherLaunchTarget } from './directoryLaunch.js';
import { useConnectData } from './useConnectData.js';
import { AppIcon, operationName, eventName } from './appPresentation.jsx';

export { operationName, eventName };
export async function appCall(method, params = {}) { return (await getClient()).call(undefined, method, params); }

/** 启动器记录（钱包本地已验证成功使用记录）+ 已知应用回退（授权/历史存在但无启动记录时仍可管理）。 */
export function useLauncher() {
  const [records, setRecords] = useState([]);
  const [knownApps, setKnownApps] = useState([]);
  const [loading, setLoading] = useState(true), [error, setError] = useState('');
  const sequence = useRef(0);
  const load = useCallback(async () => {
    const id = ++sequence.current;
    try {
      const result = await appCall('connect.launcher.list');
      if (id !== sequence.current) return;
      setRecords(result.records || []); setError('');
      try {
        const known = await appCall('connect.apps.list');
        if (id === sequence.current) setKnownApps(known.applications || []);
      } catch { /* 已知应用回退失败不影响启动器 */ }
    } catch { if (id === sequence.current) setError('应用资料读取失败，请重试。'); }
    finally { if (id === sequence.current) setLoading(false); }
  }, []);
  useEffect(() => { void load(); const off = watchTopics(['connect'], load); return () => { ++sequence.current; off(); }; }, [load]);
  return { records, knownApps, loading, error, load };
}

function recordDisplay(record) {
  return {
    name: record.name || '未命名应用',
    description: record.description || '',
    icon: record.icon || '',
  };
}

export function MarketPage({ navigate }) {
  const launcher = useLauncher(), workspace = useApplicationWorkspace();
  const [query, setQuery] = useState(''), [urlInput, setUrlInput] = useState(''), [seedInput, setSeedInput] = useState(''), [error, setError] = useState('');
  const launch = record => { workspace.requestLaunch(launcherLaunchTarget(record)).catch(() => {}); };
  const matches = record => recordDisplay(record).name.toLocaleLowerCase().includes(query.trim().toLocaleLowerCase());
  const visible = launcher.records.filter(matches);
  return <div className="app-market">
    <header className="market-heading"><div><h1>应用</h1><p className="hint">你成功使用过的应用，按使用次数排序。Files 应用在隔离沙箱中运行。</p></div></header>
    {(launcher.error || error) && <p className="error" role="alert">{error || launcher.error}</p>}
    <section className="card" aria-label="按 URL 打开">
      <form onSubmit={event => { event.preventDefault(); const value = urlInput.trim(); if (!value) return; try { const parsed = new URL(value); if (!['http:', 'https:'].includes(parsed.protocol)) throw new Error('invalid'); } catch { setError('请输入完整 HTTP(S) URL。'); return; } setError(''); workspace.requestLaunch({ kind: 'url', url: value, title: value }).catch(() => {}); }}>
        <label>按 URL 打开<input type="url" data-testid="apps-url-input" aria-label="完整入口 URL" placeholder="https://example.com/app/" value={urlInput} onChange={event => setUrlInput(event.currentTarget.value)} /></label>
        <div className="row"><button type="submit" data-testid="apps-url-open" disabled={!workspace.ready || !urlInput.trim()}>打开 URL</button></div>
      </form>
    </section>
    <section className="card" aria-label="按应用单打开">
      <h2>按应用单打开</h2>
      <div className="row">
        <label>已签名应用单文件（app.cbor）<input type="file" accept=".cbor,application/cbor" data-testid="apps-manifest-file" aria-label="已签名应用单文件（app.cbor）" onChange={event => { const file = event.currentTarget.files?.[0]; if (file) void file.arrayBuffer().then(buffer => workspace.requestLaunch({ kind: 'files', manifestBytes: new Uint8Array(buffer), title: '沙箱应用' }).catch(() => {})); event.currentTarget.value = ''; }} /></label>
      </div>
      <form onSubmit={event => { event.preventDefault(); const value = seedInput.trim().toLowerCase(); if (/^[0-9a-f]{64}$/.test(value)) workspace.requestLaunch({ kind: 'files', manifestSeedHashHex: value, title: '沙箱应用' }).catch(() => {}); }}>
        <label>应用单 Seed Hash<input type="text" data-testid="apps-seed-input" aria-label="应用单 Seed Hash" placeholder="64 hex" value={seedInput} onChange={event => setSeedInput(event.currentTarget.value)} /></label>
        <div className="row"><button type="submit" data-testid="apps-seed-open" disabled={!/^[0-9a-f]{64}$/.test(seedInput.trim().toLowerCase())}>打开沙箱应用</button></div>
      </form>
    </section>
    <section aria-label="所有应用"><div className="market-heading"><h2>所有应用</h2><input type="search" aria-label="按应用名称搜索" placeholder="搜索应用名称" value={query} onChange={event => setQuery(event.target.value)} /></div>
      <div className="market-grid" data-testid="apps-list">{visible.map(record => {
        const display = recordDisplay(record);
        return <article className="market-card" key={record.appPublicKeyHex} data-testid={`directory-card-${record.appPublicKeyHex}`}>
          <div className="market-card-heading"><AppIcon {...display} /><div><h3>{display.name}</h3><small>{record.channel === 'files' ? '沙箱应用' : '网站应用'}</small></div></div>
          <p className="hint">版本 {record.appVersion}</p>
          <p className="hint">{display.description || '打开应用，体验更多服务。'}</p>
          <div className="row"><button data-entry-url={record.url || ''} data-testid={`directory-launch-${record.appPublicKeyHex}`} disabled={!workspace.ready || workspace.busy} onClick={() => launch(record)}>打开</button><button className="ghost" onClick={() => navigate(`/app/${record.appPublicKeyHex}`)}>查看详情</button></div>
        </article>;
      })}</div>
      {!visible.length && <p className="hint" role="status">{launcher.loading ? '正在加载应用…' : query ? '没有找到匹配的应用。' : '暂无应用，可通过上方 URL 打开常用应用。'}</p>}
    </section>
  </div>;
}

export function AppDetailPage({ appId, navigate }) {
  const launcher = useLauncher(), data = useConnectData(), workspace = useApplicationWorkspace();
  const record = launcher.records.find(item => item.appPublicKeyHex === appId);
  const known = launcher.knownApps.find(item => item.applicationKey === appId);
  const entry = record || known;
  const [tab, setTab] = useState('settings'), [busy, setBusy] = useState(false), [error, setError] = useState('');
  const [sessionPage, setSessionPage] = useState({ sessions: [] });
  const [expandedSession, setExpandedSession] = useState('');
  const [operationsBySession, setOperationsBySession] = useState({});
  const [expandedOperation, setExpandedOperation] = useState('');
  const [operationDetails, setOperationDetails] = useState({});
  const [sessionPages, setSessionPages] = useState(1);
  const [operationPages, setOperationPages] = useState(1);
  useEffect(() => {
    setSessionPage({ sessions: [] });
    setExpandedSession('');
    setExpandedOperation('');
    setOperationsBySession({});
    setOperationDetails({});
    setSessionPages(1);
    setOperationPages(1);
  }, [appId]);
  useEffect(() => {
    if (tab !== 'sessions') return;
    let active = true;
    const off = watchTopics(['connect'], async () => {
      try {
        const client = await getClient();
        async function pages(kind, count, limit, extra = {}) {
          const rows = [];
          let cursor;
          for (let index = 0; active && index < count; index++) {
            const page = await client.historyList({ kind, applicationKey: appId, limit, ...extra, ...(cursor ? { cursor } : {}) });
            rows.push(...page[kind]);
            cursor = page.nextCursor;
            if (!cursor) break;
          }
          return { [kind]: rows, nextCursor: cursor };
        }
        const sessions = await pages('sessions', sessionPages, 20);
        if (!active) return;
        setSessionPage(sessions);
        if (!expandedSession) return;
        const operations = await pages('operations', operationPages, 50, { sessionId: expandedSession });
        if (!active) return;
        setOperationsBySession({ [expandedSession]: operations });
        if (!expandedOperation) return;
        const { operation } = await client.historyList({ kind: 'operation', applicationKey: appId, operationId: expandedOperation });
        if (active) setOperationDetails({ [expandedOperation]: operation });
      } catch { if (active) setError('会话记录读取失败，请重试。'); }
    });
    return () => { active = false; off(); };
  }, [tab, appId, expandedSession, expandedOperation, sessionPages, operationPages]);
  const toggleActivityOperation = id => setExpandedOperation(current => current === id ? '' : id);
  const activityTime = (at) => new Date(at).toLocaleString();
  const activityClock = (at) => new Date(at).toLocaleTimeString();
  const activityOutcome = (op) => ({ succeeded: '成功', failed: '失败', rejected: '已拒绝', canceled: '已取消', unknown: '未知' }[op.outcome] || '进行中');
  const payloadRefsOf = (value, found = []) => {
    if (Array.isArray(value)) { value.forEach(item => payloadRefsOf(item, found)); return found; }
    if (value && typeof value === 'object') {
      if (typeof value.$payload === 'number') { found.push(value); return found; }
      Object.values(value).forEach(item => payloadRefsOf(item, found));
    }
    return found;
  };
  const display = record ? recordDisplay(record) : { name: known?.name || '应用详情', description: known?.origin || '', icon: '' };
  const mutate = async (method, params) => { if (busy) return; setBusy(true); setError(''); try { await appCall(method, params); await launcher.load(); await data.reload(); } catch { setError('更改未能完成，请重试。'); } finally { setBusy(false); } };
  const connections = data.apps.connections.filter(item => item.applicationKey === appId);
  const permission = data.permissions.find(item => item.applicationKey === appId);
  const removeCard = async () => { if (busy) return; setBusy(true); setError(''); try { await appCall('connect.launcher.remove', { appPublicKeyHex: appId }); navigate('/apps'); } catch { setError('更改未能完成，请重试。'); } finally { setBusy(false); } };
  return <section className="app-market" data-testid="app-detail-page"><header className="market-heading"><h1>{display.name}</h1><p>{record?.appVersion ? `版本 ${record.appVersion}` : ""}</p><button className="ghost" onClick={() => navigate('/apps')}>返回应用</button></header>
    {(error || launcher.error || data.err) && <p role="alert" className="error">{error || launcher.error || '应用记录暂时不可用。'}</p>}
    {entry ? <><div className="market-card-heading"><AppIcon {...display} size={80} /><p className="hint">{display.description || '此应用的授权、会话及处理记录。'}</p></div><div className="row">
      {record?.url && <button data-testid={`detail-open-url-${appId}`} disabled={!workspace.ready || workspace.busy} onClick={() => workspace.requestLaunch(launcherLaunchTarget(record, 'url')).catch(() => {})}>打开网站</button>}
      {record?.manifestSeedHashHex && <button data-testid={`detail-open-files-${appId}`} disabled={!workspace.ready || workspace.busy} onClick={() => workspace.requestLaunch(launcherLaunchTarget(record, 'files')).catch(() => {})}>打开沙箱应用</button>}
      {!record?.url && !record?.manifestSeedHashHex && known?.origin && /^https?:/i.test(known.origin) && <button disabled={!workspace.ready || workspace.busy} onClick={() => workspace.requestLaunch({ kind: 'url', url: known.origin, expectedAppPublicKeyHex: appId, title: display.name }).catch(() => {})}>打开应用</button>}
      {record && <button className="ghost" data-testid={`delete-app-${appId}`} disabled={busy} onClick={() => void removeCard()}>从启动器移除</button>}</div>
      <div className="application-tabs">{[['settings', '永久授权'], ['sessions', '会话记录']].map(([key, label]) => <button className={tab === key ? 'selected' : 'ghost'} key={key} aria-pressed={tab === key} onClick={() => setTab(key)}>{label}</button>)}</div>
      {tab === 'settings' && <><p className="hint">设置属于此应用，关闭或重新打开后仍有效。</p>{['identity.get', 'cipher.encrypt', 'cipher.decrypt'].map(method => <div className="application-setting" key={method}><strong>{operationName(method)}</strong><span>自动执行（固定）</span></div>)}<div className="application-setting"><strong>{operationName('intent.sign')}</strong><span>{data.err ? '状态未知' : permission?.methods?.includes('intent.sign') ? '永久签名已开启（仅已识别域名指令）' : '每次询问'}</span>{permission?.methods?.includes('intent.sign') && <button disabled={busy || !!data.err} data-testid="revoke-perm-intent.sign" onClick={() => mutate('connect.permissions.revoke', { applicationKey: appId, method: 'intent.sign' })}>关闭永久签名</button>}</div><div className="application-setting"><strong>{operationName('payment.pay')}</strong><span>每次询问</span></div><p className="hint">永久意图签名只能在实际审批中开启（仅已识别的域名服务指令）；付款每次询问。</p></>}
      {tab === 'sessions' && <>{connections.length > 0 && <button data-testid="disconnect-app" disabled={busy} onClick={() => mutate('connect.auth.revoke', { appPublicKeyHex: appId })}>断开此应用全部连接</button>}
        {(sessionPage.sessions || []).map(session => {
          const ops = operationsBySession[session.id];
          const range = session.endedAt ? `${activityTime(session.startedAt)} — ${activityClock(session.endedAt)}` : `${activityTime(session.startedAt)} — 至今`;
          return <div className="application-session" key={session.id}>
            <button type="button" className="ghost" aria-expanded={expandedSession === session.id} onClick={() => { setExpandedSession(expandedSession === session.id ? '' : session.id); setExpandedOperation(''); setOperationPages(1); }}>
              <strong>{session.status === 'connected' || session.status === 'establishing' ? '● 当前会话' : '○ 历史会话'}</strong> <span>{range}</span>
              <span>{` · ${session.operationCount || 0} 次操作`}{session.signCount > 0 ? ` · ${session.signCount} 次签名` : ''}{session.spendSats && session.spendSats !== '0' ? ` · 支出 ${session.spendSats} sat` : ''}{session.pendingSats && session.pendingSats !== '0' ? ` · ${session.pendingSats} sat 待核实` : ''}{session.endReason ? ` · ${session.endReason}` : ''}</span>
            </button>
            {expandedSession === session.id && <>
              {!ops && <p className="hint">读取中…</p>}
              {ops?.operations?.map(operation => {
                const detail = operationDetails[operation.id];
                const refs = detail ? [...payloadRefsOf(detail.requestMessage), ...payloadRefsOf(detail.resultMessage), ...payloadRefsOf(detail.eventMessage)] : [];
                return <div className="application-operation" key={operation.id}>
                  <button type="button" className="ghost" aria-expanded={expandedOperation === operation.id} onClick={() => void toggleActivityOperation(operation.id)}>
                    <span>{activityClock(operation.receivedAt)}</span> <span>{operation.method ? operationName(operation.method) : operation.kind}</span> <span>{activityOutcome(operation)}</span>
                    {typeof operation.facts?.paymentTotalSats === 'string' ? <span>{` · -${operation.facts.paymentTotalSats} sat`}</span> : null}
                    {typeof operation.facts?.paymentPendingSats === 'string' ? <span>{` · ${operation.facts.paymentPendingSats} sat 待核实`}</span> : null}
                  </button>
                  {expandedOperation === operation.id && (detail ? <div className="application-operation-detail">
                    <dl>
                      <dt>执行结果</dt><dd>{activityOutcome(detail)}</dd>
                      {detail.facts?.authorization ? <><dt>授权方式</dt><dd>{String(detail.facts.authorization.basis || '')}</dd></> : null}
                      {typeof detail.facts?.paymentTotalSats === 'string' ? <><dt>实际支出</dt><dd>{detail.facts.paymentTotalSats} sat</dd></> : null}
                      {detail.finishedAt ? <><dt>执行耗时</dt><dd>{detail.finishedAt - detail.receivedAt} ms</dd></> : null}
                    </dl>
                    {detail.facts && <details><summary>钱包业务解释与授权事实</summary><pre>{JSON.stringify(detail.facts, null, 2)}</pre></details>}
                    {detail.requestMessage && <details><summary>完整请求报文</summary><pre>{JSON.stringify(detail.requestMessage, null, 2)}</pre></details>}
                    {detail.resultMessage && <details><summary>完整响应报文</summary><pre>{JSON.stringify(detail.resultMessage, null, 2)}</pre></details>}
                    {detail.eventMessage && <details><summary>事件报文</summary><pre>{JSON.stringify(detail.eventMessage, null, 2)}</pre></details>}
                    {refs.length > 0 && <details><summary>负载描述</summary><pre>{JSON.stringify(refs, null, 2)}</pre></details>}
                  </div> : <p className="hint">读取中…</p>)}
                </div>;
              })}
              {ops && !ops.operations?.length && <p className="hint">本次会话暂无操作。</p>}
              {ops?.nextCursor && <button className="ghost" onClick={() => setOperationPages(n => n + 1)}>加载更多</button>}
            </>}
          </div>;
        })}
        {!sessionPage.sessions?.length && <p className="hint">还没有会话记录。</p>}
        {sessionPage.nextCursor && <button className="ghost" onClick={() => setSessionPages(n => n + 1)}>加载更多</button>}
      </>}
    </> : <p className="hint" role="status">{launcher.loading ? '正在加载应用…' : launcher.error ? '暂时无法读取此应用。' : '未找到此应用。'}</p>}
  </section>;
}
