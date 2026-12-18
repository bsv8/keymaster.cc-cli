import React, { useCallback, useEffect, useRef, useState } from 'react';
import { getClient } from './client.js';
import { watchTopics } from './subscribe.js';
import { useApplicationWorkspace } from './workspace.jsx';
import { directoryLaunchTarget, prepareDirectoryEntry, selectedDirectoryTarget } from './directoryLaunch.js';
import { useConnectData } from './useConnectData.js';
import { AppIcon, operationName, eventName } from './appPresentation.jsx';

export async function appCall(method, params = {}) { return (await getClient()).call(undefined, method, params); }
function Star({ favorite, disabled, onClick, testId }) { const label = favorite ? '取消收藏' : '收藏'; return <button type="button" className="ghost market-star" aria-label={label} title={label} aria-pressed={!!favorite} disabled={disabled} onClick={onClick} data-testid={testId}><span aria-hidden="true">{favorite ? '★' : '☆'}</span></button>; }
export function useMarket() {
  const [data, setData] = useState({ entries: [], favorites: {}, knownApplications: {}, deletedKeys: [] });
  const [deployments, setDeployments] = useState([]);
  const [historicalApps, setHistoricalApps] = useState([]);
  const [loading, setLoading] = useState(true), [error, setError] = useState('');
  const sequence = useRef(0);
  const load = useCallback(async () => {
    const id = ++sequence.current;
    try {
      const result = await appCall('connect.directory.list');
      if (id !== sequence.current) return;
      setData(result); setError('');
      const [installed, known] = await Promise.all([appCall('connect.deployment.list'), appCall('connect.apps.list')]);
      if (id === sequence.current) setHistoricalApps(known.applications || []);
      if (id === sequence.current) setDeployments(installed.deployments || []);
    } catch { if (id === sequence.current) setError('应用资料读取失败，请重试。'); }
    finally { if (id === sequence.current) setLoading(false); }
  }, []);
  useEffect(() => { void load(); const off = watchTopics(['connect'], load); return () => { ++sequence.current; off(); }; }, [load]);
  // 用户手动删除的 App 不进入目录展示；新的已验证连接清除删除标记后恢复。
  const deleted = new Set(data.deletedKeys || []);
  const entries = [...(data.entries || [])];
  for (const [key, display] of Object.entries(data.knownApplications || {})) {
    if (deleted.has(key) || entries.some(entry => entry.appPublicKeyHex === key)) continue;
    entries.push({ appPublicKeyHex: key, ...display, urls: [], files: [], favorite: !!data.favorites?.[key] });
  }
  for (const app of historicalApps) {
    if (deleted.has(app.applicationKey) || entries.some(entry => entry.appPublicKeyHex === app.applicationKey)) continue;
    entries.push({ appPublicKeyHex: app.applicationKey, name: '使用过的应用', urls: [], files: [], favorite: !!data.favorites?.[app.applicationKey] });
  }
  return { ...data, entries, deployments, loading, error, load };
}
export function entryPresentation(entry, deployments) {
  const selected = selectedDirectoryTarget(entry);
  const channel = selected.url ? entry.urls?.find(item => item.url === selected.url) : entry.files?.find(item => item.indexseedhashhex === selected.indexseedhashhex);
  const display = channel?.display || entry;
  return { name: display.name || entry.name || '未命名应用', description: display.description || '', icon: selected.url || !selected.indexseedhashhex ? display.icon : deployments.find(item => item.indexseedhashhex === selected.indexseedhashhex && item.status === 'serving')?.iconUrl, url: selected.url };
}
export function MarketPage({ navigate }) {
  const market = useMarket(), workspace = useApplicationWorkspace();
  const [query, setQuery] = useState(''), [busy, setBusy] = useState(false), [error, setError] = useState('');
  const mutation = useRef(false);
  const changeFavorite = async entry => { if (mutation.current) return; mutation.current = true; setBusy(true); setError(''); try { await appCall('connect.directory.favorite', { appPublicKeyHex: entry.appPublicKeyHex, favorite: !entry.favorite }); await market.load(); } catch { setError('收藏更改未能保存。'); } finally { mutation.current = false; setBusy(false); } };
  const launch = entry => workspace.requestLaunch(directoryLaunchTarget(entry, () => prepareDirectoryEntry(entry, appCall)));
  const card = (entry, favorite = false) => {
    const key = entry.appPublicKeyHex, display = entryPresentation(entry, market.deployments), selected = selectedDirectoryTarget(entry);
    return <article className="market-card" key={key} data-testid={`${favorite ? 'favorite-card' : 'directory-card'}-${key}`}>
      <div className="market-card-heading"><AppIcon {...display} /><div><h3>{display.name}</h3><small>{entry.favorite ? '已收藏' : '应用'}</small></div></div>
      <p className="hint">{entry.appVersion ? `版本 ${entry.appVersion}` : ""}</p>
      <p className="hint">{display.description || '打开应用，体验更多服务。'}</p>
      <div className="row"><button data-entry-url={selected.url} data-testid={favorite ? `favorite-launch-${key}` : `directory-launch-${key}`} disabled={!workspace.ready || workspace.busy || (!selected.url && !selected.indexseedhashhex)} onClick={() => launch(entry)}>打开</button><button className="ghost" onClick={() => navigate(`/app/${key}`)}>查看详情</button><Star favorite={entry.favorite} disabled={busy} onClick={() => changeFavorite(entry)} testId={`${favorite ? 'unfavorite' : 'favorite'}-${key}`} /></div>
    </article>;
  };
  const matches = entry => entryPresentation(entry, market.deployments).name.toLocaleLowerCase().includes(query.trim().toLocaleLowerCase());
  const visible = market.entries.filter(matches);
  return <div className="app-market">
    <header className="market-heading"><div><h1>应用市场</h1><p className="hint">发现应用，管理授权与使用记录。</p></div><button className="ghost" onClick={() => navigate('/settings/market')}>添加应用</button></header>
    {(market.error || error) && <p className="error" role="alert">{error || market.error}</p>}
    <section className="card" aria-label="收藏应用"><h2>收藏应用</h2><div className="market-grid" data-testid="apps-favorites">{market.entries.filter(entry => entry.favorite).map(entry => card(entry, true))}</div>{!market.entries.some(entry => entry.favorite) && <p className="hint">还没有收藏应用，可以在下方收藏。</p>}</section>
    <section aria-label="所有应用"><div className="market-heading"><h2>所有应用</h2><input type="search" aria-label="按应用名称搜索" placeholder="搜索应用名称" value={query} onChange={event => setQuery(event.target.value)} /></div>
      <div className="market-grid" data-testid="apps-list">{visible.map(entry => card(entry))}</div>
      {!visible.length && <p className="hint" role="status">{market.loading ? '正在加载应用…' : query ? '没有找到匹配的应用。' : '暂无应用。'}</p>}
    </section>
  </div>;
}

export function AppDetailPage({ appId, navigate }) {
  const market = useMarket(), data = useConnectData(), workspace = useApplicationWorkspace();
  const entry = market.entries.find(entry => entry.appPublicKeyHex === appId);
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
        // 每次从第一页按新游标重读已展开范围，避免新记录插入后跨页重复。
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
  const display = entry ? entryPresentation(entry, market.deployments) : { name: '应用详情' };
  const mutate = async (method, params) => { if (busy) return; setBusy(true); setError(''); try { await appCall(method, params); await market.load(); await data.reload(); } catch { setError('更改未能完成，请重试。'); } finally { setBusy(false); } };
  const connections = data.apps.connections.filter(item => item.applicationKey === appId);
  const permission = data.permissions.find(item => item.applicationKey === appId);
  return <section className="app-market" data-testid="app-detail-page"><header className="market-heading"><h1>{display.name}</h1><p>{entry?.appVersion ? `版本 ${entry.appVersion}` : ""}</p><button className="ghost" onClick={() => navigate('/apps')}>返回应用市场</button></header>
    {(error || market.error || data.err) && <p role="alert" className="error">{error || market.error || '应用记录暂时不可用。'}</p>}
    {entry ? <><div className="market-card-heading"><AppIcon {...display} size={80} /><p className="hint">{entry.appVersion ? `版本 ${entry.appVersion}` : ""}</p>
      <p className="hint">{display.description || '此应用的授权、会话及处理记录。'}</p></div><div className="row"><button disabled={!workspace.ready || workspace.busy || (!selectedDirectoryTarget(entry).url && !selectedDirectoryTarget(entry).indexseedhashhex)} onClick={() => workspace.requestLaunch(directoryLaunchTarget(entry, () => prepareDirectoryEntry(entry, appCall)))}>打开应用</button><Star favorite={entry.favorite} disabled={busy} onClick={() => mutate('connect.directory.favorite', { appPublicKeyHex: appId, favorite: !entry.favorite })} /><button className="ghost" data-testid={`delete-app-${appId}`} disabled={busy} onClick={async () => { await mutate('connect.directory.remove', { appPublicKeyHex: appId }); }}>删除应用</button></div>
      {(entry.urls?.length || 0) + (entry.files?.length || 0) > 1 && <label>首选入口<select aria-label="首选入口" value={entry.selected?.url ? `url:${entry.selected.url}` : entry.selected?.indexseedhashhex ? `files:${entry.selected.indexseedhashhex}` : entry.urls?.length ? `url:${entry.urls[0].url}` : `files:${entry.files[0].indexseedhashhex}`} onChange={event => { const value = event.target.value; void mutate('connect.directory.select', { appPublicKeyHex: appId, ...(value.startsWith('url:') ? { url: value.slice(4) } : { indexseedhashhex: value.slice(6) }) }); }}>{entry.urls?.map((item, index) => <option key={item.url} value={`url:${item.url}`}>网页入口 {index + 1}</option>)}{entry.files?.map((item, index) => <option key={item.indexseedhashhex} value={`files:${item.indexseedhashhex}`}>Files 渠道</option>)}</select></label>}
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
      {market.deployments.filter(item => item.appPublicKeyHex === appId && item.status === 'serving').map(item => <button className="ghost" key={item.deploymentId} disabled={busy} onClick={() => mutate('connect.deployment.stop', { deploymentId: item.deploymentId })}>停止文件应用服务</button>)}
    </> : <p className="hint" role="status">{market.loading ? '正在加载应用…' : market.error ? '暂时无法读取此应用。' : '未找到此应用。'}</p>}
  </section>;
}
