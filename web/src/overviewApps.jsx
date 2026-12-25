import React, { useCallback, useEffect, useRef, useState } from 'react';
import { getClient } from './client.js';
import { watchTopics } from './subscribe.js';
import { useApplicationWorkspace } from './workspace.jsx';
import { launcherLaunchTarget } from './directoryLaunch.js';

function AppIcon({ source, name }) {
  const [failed, setFailed] = useState(false);
  useEffect(() => setFailed(false), [source]);
  return <span className="overview-app-icon" aria-hidden="true">{source && !failed
    ? <img src={source} alt="" width="72" height="72" loading="lazy" referrerPolicy="no-referrer" onError={() => setFailed(true)} />
    : <span>{Array.from(name)[0]?.toLocaleUpperCase() || 'A'}</span>}</span>;
}

/** 首页只投影本地启动记录，不联网、不触发采购。 */
export function OverviewApps({ onBrowse }) {
  const workspace = useApplicationWorkspace();
  const [entries, setEntries] = useState([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const sequence = useRef(0);
  const load = useCallback(async () => {
    const current = ++sequence.current;
    setLoading(true);
    try {
      const client = await getClient();
      const result = await client.call(undefined, 'connect.launcher.list', {});
      if (current !== sequence.current) return;
      setEntries(result.records || []); setError('');
    } catch (cause) { if (current === sequence.current) setError(String(cause.message || cause)); }
    finally { if (current === sequence.current) setLoading(false); }
  }, []);
  useEffect(() => {
    void load();
    const stop = watchTopics(['connect'], load);
    return () => { ++sequence.current; stop(); };
  }, [load]);
  const launch = record => { workspace.requestLaunch(launcherLaunchTarget(record)).catch(() => {}); };
  return <section className="card overview-apps" aria-labelledby="overview-apps-title" data-testid="overview-apps">
    <div className="overview-apps-heading"><h2 id="overview-apps-title">应用</h2><button type="button" className="ghost" onClick={onBrowse}>全部应用</button></div>
    {error && <p className="error" role="alert">应用加载失败：{error} <button type="button" onClick={load}>重试</button></p>}
    {!entries.length && !error && <p className="hint" role="status">{loading ? '正在加载应用…' : '暂无应用。访问网站并连接钱包登录后，应用会显示在这里。'}</p>}
    <ul className="overview-app-grid" aria-label="应用快捷入口" aria-busy={loading}>
      {entries.map(entry => {
        const name = entry.name || '未命名应用';
        return <li key={entry.id}><button type="button" className="overview-app-tile" data-testid={`overview-app-${entry.id}`} disabled={!workspace.ready || workspace.busy || !launcherLaunchTarget(entry)} onClick={() => launch(entry)} title={name}>
          <AppIcon source={entry.icon || ''} name={name} /><span className="overview-app-name">{name}</span>
        </button></li>;
      })}
    </ul>
  </section>;
}
