import React, { useEffect, useLayoutEffect, useId, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { decideApproval } from './connect.js';
import { interpretLockingScript } from 'keymaster-connect/script';
import { t } from './i18n.js';
import { useConnectData } from './useConnectData.js';
import { AppIcon, operationName, eventName } from './appPresentation.jsx';
import { useLauncher } from './appMarket.jsx';

/** 双 Chevron 图标与 cc 的 lucide ChevronsLeft/Right 同路径（CLI 未引入图标库）。 */
function ChevronsLeft({ size = 16 }) {
  return <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d="m11 17-5-5 5-5" /><path d="m18 17-5-5 5-5" /></svg>;
}
function ChevronsRight({ size = 18 }) {
  return <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d="m6 17 5-5-5-5" /><path d="m13 17 5-5-5-5" /></svg>;
}

function fmtTime(ms) {
  try { return new Date(ms).toLocaleString(); } catch { return String(ms); }
}

function ApprovalCard({ approval, wallet, onDecide, disabled }) {
  const [grantAuto, setGrantAuto] = useState(false);
  const [busy, setBusy] = useState(false);
  const [decideErr, setDecideErr] = useState('');
  useEffect(() => { setGrantAuto(false); setDecideErr(''); }, [approval.id]);
  const decide = async (decision) => {
    setBusy(true);
    setDecideErr('');
    try {
      await onDecide(approval, decision, grantAuto);
    } catch (e) {
      setDecideErr(String(e?.message || e));
    } finally {
      setBusy(false);
    }
  };
  const params = approval.params || {};
  return (
    <div data-testid={`approval-${approval.id}`} data-method={approval.method}>
      <p className="mono">{t('钱包')} {wallet?.network || '—'} {wallet?.address ? wallet.address.slice(0, 8) + '…' : ''}</p>
      {approval.method === 'identity.get' && (
        <div className="mono">
          <p>{t('请求内容')} {params.text || '—'}</p>
          <p>{t('用途')} {(params.claims || []).join(', ') || '—'} · {t('有效期')} {t('自钱包签发时起 5 分钟')}</p>
          <p>{t('绑定来源')} {params.aud || approval.origin}</p>
        </div>
      )}
      {approval.method === 'intent.sign' && (
        <div className="mono">
          {params.walletExplanation && <p>{t('钱包说明')} {params.walletExplanation}</p>}
          <p>{t('应用自述（未经钱包核验）')} {params.text || '—'} · {t('类型')} {params.contentType || '—'}</p>
          <p>{t('有效期')} {t('自钱包签发时起 5 分钟')} · {t('绑定来源')} {params.aud || approval.origin}</p>
          <p>{t('附件大小')} {approval.contentSize ?? approval.attachmentSizes?.content ?? '—'} · SHA-256 <code>{approval.contentSha256Hex || '—'}</code></p>
        </div>
      )}
      {(approval.method === 'cipher.encrypt' || approval.method === 'cipher.decrypt') && (
        <div className="mono">
          <p>{t('操作类型')} {operationName(approval.method)} · {t('应用隔离')} · {t('内容类型')} {params.contentType || '—'}</p>
          <p>{t('附件大小')} {JSON.stringify(approval.attachmentSizes || {})} · {t('解密默认不展示明文，仅展示类型与大小；批准后由原窗口执行。')}</p>
          {approval.expiresAt && <p>{t('期限')} {fmtTime(approval.expiresAt)}</p>}
        </div>
      )}
      {approval.method === 'payment.pay' && <PaymentPreview params={params} />}
      {(approval.status === 'cancelled' || approval.status === 'rejected') && <p className="error">{t('当前申请已结束或连接已失效。没有可批准的请求。')}</p>}
      {approval.method === 'intent.sign' && params.intentKnown === true && (
        <label className="check" style={{ margin: '8px 0' }}>
          <input type="checkbox" data-testid={`grant-auto-${approval.id}`} checked={grantAuto} disabled={disabled || busy || approval.status !== 'pending'} onChange={(e) => setGrantAuto(e.target.checked)} />
          {t('永久意图签名：仅已识别的域名服务指令可自动签署，签署可能产生业务责任。')}
        </label>
      )}
      {decideErr && <p className="error">{decideErr}</p>}
      <div className="row">
        <button type="button" data-testid={`approve-${approval.id}`} disabled={disabled || busy || approval.status !== 'pending'} onClick={() => decide('approve')}>{approval.method === 'payment.pay' && params.mapPublication ? t('同意发布') : t('批准')}</button>
        <button type="button" data-testid={`reject-${approval.id}`} className="danger" disabled={disabled || busy || approval.status !== 'pending'} onClick={() => decide('reject')}>{t('拒绝')}</button>
      </div>
      <p className="hint">{t('连接后可自动获取身份和加解密。付款需逐笔确认，意图签名按应用设置处理。')}</p>
    </div>
  );
}

function PaymentPreview({ params }) {
  const publication = params?.mapPublication;
  const quote = params?.domainRegistrationQuote;
  const order = params?.domainOrder;
  const interpretation = params?.interpretation;
  const outputs = Array.isArray(params?.outputs) ? params.outputs : [];
  let total = 0n;
  try { for (const o of outputs) total += BigInt(o.amount || 0); } catch { /* ignore */ }
  return (
    <div className="mono" style={{ marginTop: 8 }}>
      {publication && <>
        <strong>{publication.type === 'reply' ? '发布回复' : publication.format.startsWith('application/') ? '发布数据引用' : '发布文章'} · MAP v1</strong>
        <p>内容格式 {publication.format} · 作者 当前钱包 <code>{publication.authorPublicKeyHex}</code></p>
        <p>内容引用 <code>{publication.content}</code></p>
        {publication.father && <p>回复目标 <code>{publication.father}</code></p>}
        <p>本次操作将使用你的身份签署发布内容，并将发布记录永久写入区块链。</p>
      </>}
      {quote && <>
        <strong>域名注册付款</strong>
        <p>注册域名 <code>{quote.name}</code> · {quote.years} 年 · {quote.amount} sat · 截止高度 {quote.stopHeight}</p>
        <p>买方 <code>{quote.buyerPublicKeyHex}</code></p>
        {quote.publisherAddress ? <p>发布者收款 <code>{quote.publisherAddress}</code></p> : null}
        {quote.verified ? <p>发布者签名已验证。</p> : null}
      </>}
      {order && <>
        <strong>域名订单付款</strong>
        <p>订单标识 <code>{order.orderId}</code></p>
      </>}
      {Array.isArray(interpretation?.unknownReasons) ? interpretation.unknownReasons.map((reason, i) => <p key={i}>警告：{reason}</p>) : null}
      <p>{t('业务输出总额')} {total.toString()} sat · {t('矿工费')} {String(params?.feeSatoshis || 0)} sat · {t('找零')} {String(params?.changeSatoshis || 0)} sat · {t('实际支出')} {(() => { try { return (total + BigInt(params?.feeSatoshis || 0)).toString(); } catch { return '—'; } })()} sat（含费）</p>
      <p>{t('批准绑定已保存计划，不重新选币；计划改变需重新确认。')}</p>
      {publication ? <details><summary>签名前的输出模板</summary><code>{outputs[0]?.script}</code></details> : <ol>
        {outputs.map((o, i) => {
          const scriptHex = String(o.script || '').toLowerCase();
          let label = '未知脚本';
          let detail = '不认识此脚本，无法解释其用途';
          try {
            const it = interpretLockingScript(scriptHex, Number(o.amount || 0));
            if (it.kind === 'p2pkh') { label = 'P2PKH'; detail = `收款地址 ${it.addressMainnet} / ${it.addressTestnet}，金额 ${o.amount} sat`; }
            else if (it.kind === 'p2pk') { label = 'P2PK'; detail = `收款公钥 ${it.publicKeyHex}，金额 ${o.amount} sat`; }
            else if (it.kind === 'multisig') { label = `标准多签 ${it.m}/${it.n}`; detail = `所需签名数 ${it.m}，公钥 ${it.publicKeysHex.join(', ')}，金额 ${o.amount} sat`; }
            else if (it.kind === 'op_return') { label = '数据输出'; detail = `数据 ${it.dataHex || '(空)'}${it.dataText ? `（文本：${it.dataText}）` : ''}，金额 ${o.amount} sat`; }
          } catch { /* ignore */ }
          return <li key={i}><div>#{i} [{label}] {String(o.amount)} sat</div><div>{detail}</div><div>完整脚本 <code>{scriptHex}</code></div></li>;
        })}
      </ol>}
    </div>
  );
}

function ActivityRow({ title, status, origin, at, pending = false, onInteraction, children }) {
  const detailId = useId();
  const [expandedOverride, setExpandedOverride] = useState();
  const expanded = expandedOverride ?? pending;
  return <li className="activity-row">
    <button type="button" className="application-queue-item" aria-expanded={expanded} aria-controls={detailId} onClick={() => {
      setExpandedOverride(!expanded);
      onInteraction?.();
    }}>
      <span className="activity-title">{title}</span><span className="activity-status">{status}</span>
      {origin && <span className="activity-origin">{origin}</span>}
      {at != null && <time>{fmtTime(at)}</time>}
    </button>
    <div id={detailId} className="activity-detail" hidden={!expanded}>{expanded && children}</div>
  </li>;
}

/** 分组与排序仿 cc ApplicationActivityGroups：待办组优先、组间按最新活动倒序；组内待办与历史合并，待办优先再按时间倒序。 */
function ActivityGroups({ approvals, history, connections, market, wallet }) {
  const connectedApps = new Set(connections.map(connection => connection.applicationKey));
  const groups = new Map();
  const groupFor = (key) => {
    let group = groups.get(key);
    if (!group) { group = { id: key, pending: [], events: [], latest: 0 }; groups.set(key, group); }
    return group;
  };
  for (const approval of approvals) {
    const group = groupFor(approval.appPublicKeyHex || approval.origin);
    group.pending.push(approval);
    group.latest = Math.max(group.latest, approval.createdAt || 0);
  }
  for (const event of history) {
    const group = groupFor(event.applicationKey || event.origin);
    group.events.push(event);
    group.latest = Math.max(group.latest, event.at || 0);
  }
  if (!groups.size) return <p className="application-note">{t('还没有应用处理记录。')}</p>;
  const ordered = [...groups.values()].sort((a, b) => Number(b.pending.length > 0) - Number(a.pending.length > 0) || b.latest - a.latest);
  return <div className="activity-groups">{ordered.map(group => {
    const key = group.id;
    const entry = market.records.find(entry => entry.appPublicKeyHex === key);
    const display = entry ? { name: entry.name, icon: entry.icon } : (market.knownApps.find(app => app.applicationKey === key) || {});
    const name = display.name || t('应用连接申请');
    const connected = connectedApps.has(key);
    const status = t(connected ? '已连接' : '未连接');
    const rows = [
      ...group.pending.map(item => ({ type: 'pending', item, at: item.createdAt || 0 })),
      ...group.events.map(event => ({ type: 'event', event, at: event.at || 0 })),
    ].sort((a, b) => Number(b.type === 'pending') - Number(a.type === 'pending') || b.at - a.at);
    return <section className="activity-group" key={key}>
      <header>
        <AppIcon icon={display.icon} url={entry?.urls?.[0]?.url} name={name} size={36} />
        <h3>{name}</h3>
        <span className="application-connection-light" data-connected={connected} role="img" aria-label={status} title={status} />
      </header>
      <ul>
        {rows.map(row => row.type === 'pending'
          ? <ActivityRow key={`pending:${row.item.id}`} title={operationName(row.item.method)} status={t('等待授权')} origin={row.item.origin} at={row.item.createdAt} pending>
            <ApprovalCard approval={row.item} wallet={wallet} onDecide={decide} disabled={false} />
          </ActivityRow>
          : <ActivityRow key={`history:${row.event.id}`} title={operationName(row.event.method)} status={eventName(row.event)} origin={row.event.origin} at={row.event.at}>
            <p>{t(row.event.auto ? '使用已有永久授权' : '人工处理或连接事件')}</p>
            {row.event.errorCode && <p>{t('错误代码')} {row.event.errorCode}</p>}
            {row.event.detail && <p>{t('详情')} {row.event.detail}</p>}
          </ActivityRow>)}
      </ul>
    </section>;
  })}</div>;
}

async function decide(approval, decision, grantAuto) {
  await decideApproval(approval.id, decision, grantAuto);
}

export function GlobalApproval({ wallet, showSettings }) {
  const { approvals, apps, err, history } = useConnectData();
  const market = useLauncher();
  const [settingsOutlet, setSettingsOutlet] = useState(null);
  useEffect(() => { setSettingsOutlet(showSettings ? document.getElementById('application-reminders-settings') : null); }, [showSettings]);
  const autoSeen = useRef(new Set());
  const [open, setOpen] = useState(false);
  const [closing, setClosing] = useState(false);
  const [sound, setSound] = useState('off');
  const [notification, setNotification] = useState('未开启');
  const [reminder, setReminder] = useState('');
  const dialog = useRef(null);
  const pressedBackdrop = useRef(false);
  const audio = useRef(null);
  const notified = useRef(new Set());
  const soundAt = useRef(0);
  const originalTitle = useRef(document.title);
  const originalIcon = useRef(null);
  const count = approvals.length;
  const pendingKey = approvals.map((a) => a.id).join('|');

  const review = () => {
    setClosing(false);
    setOpen(true);
  };

  const play = async (manual) => {
    if (!audio.current || audio.current.state !== 'running') { if (sound !== 'off') setSound('failed'); return; }
    if (Date.now() - soundAt.current < 1200) return;
    soundAt.current = Date.now();
    try {
      const osc = audio.current.createOscillator();
      const gain = audio.current.createGain();
      osc.connect(gain); gain.connect(audio.current.destination);
      osc.frequency.setValueAtTime(manual ? 740 : 440, audio.current.currentTime);
      if (manual) osc.frequency.setValueAtTime(550, audio.current.currentTime + 0.13);
      gain.gain.setValueAtTime(0.075, audio.current.currentTime);
      gain.gain.exponentialRampToValueAtTime(0.001, audio.current.currentTime + 0.35);
      osc.start(); osc.stop(audio.current.currentTime + 0.35);
      osc.onended = () => { osc.disconnect(); gain.disconnect(); };
    } catch { setSound('failed'); }
  };

  useEffect(() => {
    const fresh = approvals.filter((a) => !notified.current.has(a.id));
    for (const a of fresh) notified.current.add(a.id);
    if (!fresh.length) return;
    void play(true);
    if (document.hidden && typeof Notification !== 'undefined' && Notification.permission === 'granted') {
      try {
        const notice = new Notification('Keymaster · 新的应用授权请求', { body: `有 ${count} 项待处理，请回到钱包核对来源和请求。`, tag: 'keymaster-application-approval' });
        notice.onclick = () => { window.focus(); review(); notice.close(); };
      } catch { setNotification('系统通知发送失败'); }
    }
  }, [pendingKey]);

  useEffect(() => {
    const freshAuto = (history || []).filter((e) => e.auto && (e.kind === 'executed' || e.kind === 'auto-approved') && !autoSeen.current.has(e.id));
    for (const e of freshAuto) autoSeen.current.add(e.id);
    if (freshAuto.length) {
      setReminder(`\u5df2\u6709\u8bb8\u53ef\u81ea\u52a8\u6267\u884c ${freshAuto.length} \u9879\uff1b\u8bf7\u5728\u5e94\u7528\u65e5\u5fd7\u67e5\u770b\u5b9e\u9645\u7ed3\u679c\u3002`);
      void play(false);
    }
  }, [history]);

  useEffect(() => {
    const icon = document.querySelector('link[rel="icon"]');
    if (originalIcon.current === null && icon) originalIcon.current = icon.href;
    document.title = count ? `(${count} 待授权) Keymaster` : originalTitle.current;
    document.body.toggleAttribute('data-application-pending', count > 0);
    if (icon) icon.href = count ? 'data:image/svg+xml,' + encodeURIComponent('<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="7" fill="#126451"/><text x="7" y="24" fill="white" font-size="23">K</text><circle cx="26" cy="6" r="6" fill="#eba53b"/></svg>') : originalIcon.current ?? icon.href;
    return () => { document.body.removeAttribute('data-application-pending'); document.title = originalTitle.current; if (icon && originalIcon.current) icon.href = originalIcon.current; };
  }, [count]);

  // 滑出动画完成再卸载内容；无过渡（减少动态效果）时 getAnimations 为空、立即关闭，与 cc 一致。
  useLayoutEffect(() => {
    const panel = dialog.current;
    if (!panel) return;
    if (!open) {
      if (panel.open) panel.close();
      return;
    }
    if (!panel.open) panel.showModal();
    if (!closing) return;
    let active = true;
    void Promise.allSettled(panel.getAnimations().map(animation => animation.finished)).then(() => {
      if (active) setOpen(false);
    });
    return () => { active = false; };
  }, [open, closing]);

  useEffect(() => () => { try { audio.current?.close(); } catch { /* ignore */ } }, []);

  const label = `${t('待审批')} ${count}`;
  const heading = <>{t('待审批')}<span className="application-controls__badge">{count}</span></>;
  return (
    <>
      <span className="application-controls">
        <button type="button" aria-label={label} title={label} aria-haspopup="dialog" aria-expanded={open}
          aria-controls="application-activity-dialog" data-pending={count > 0} data-testid="global-pending" onClick={() => review()}>
          <ChevronsLeft size={16} />
          <span className="application-controls__label" aria-hidden="true"><span>{heading}</span></span>
        </button>
      </span>
      {settingsOutlet && createPortal(<div className="row">
      <button type="button" className="ghost" onClick={async () => { try { audio.current ??= new AudioContext(); await audio.current.resume(); if (audio.current.state !== 'running') throw new Error(); setSound('ready'); await play(true); } catch { setSound('failed'); } }}>{sound === 'off' ? t('启用 / 试听提示音') : sound === 'failed' ? t('声音未启用 · 重试') : t('试听提示音')}</button>
      <button type="button" className="ghost" title={t('浏览器可能限制后台发声和系统通知；静音、勿扰与挂起无法绕过')} onClick={async () => { try { if (typeof Notification === 'undefined') { setNotification(t('浏览器不支持')); return; } const p = await Notification.requestPermission(); setNotification(p === 'granted' ? t('已允许') : t('未获允许')); } catch { setNotification(t('开启失败')); } }}>{t('系统通知')}：{notification}</button>
      </div>, settingsOutlet)}
      {createPortal(<>
        {reminder ? <aside className="application-automatic" role="status">{reminder}<button type="button" onClick={() => setReminder('')}>{t('关闭')}</button></aside> : null}
        <dialog ref={dialog} id="application-activity-dialog" data-application-approval data-testid="connect-approval-dialog" className="application-drawer"
          data-closing={closing} data-pending={count > 0} aria-labelledby="application-approval-title"
          onPointerDownCapture={event => {
            // 原生遮罩的事件目标也是 dialog，按下和点击都须在面板左侧。
            pressedBackdrop.current = event.isPrimary && event.button === 0 &&
              event.target === event.currentTarget && event.clientX < event.currentTarget.getBoundingClientRect().left;
          }}
          onPointerCancel={() => { pressedBackdrop.current = false; }}
          onClick={event => {
            if (pressedBackdrop.current && event.target === event.currentTarget &&
                event.clientX < event.currentTarget.getBoundingClientRect().left) setClosing(true);
            pressedBackdrop.current = false;
          }}
          onCancel={event => { event.preventDefault(); setClosing(true); }}
          onClose={() => { if (!dialog.current?.open) setOpen(false); }}>
          <header>
            <h2 id="application-approval-title" aria-label={`${t('应用处理记录')} ${t('待处理 {count}', { count })}`}>
              {heading}
            </h2>
            <button type="button" aria-label={t('关闭审批，返回原工作')} onClick={() => setClosing(true)}>
              <ChevronsRight size={18} />
            </button>
          </header>
          <div className="application-drawer-body">
            {count > 0 && sound === 'failed' && <p role="status">{t('提示音未播放')}</p>}
            {err && <p className="error">{err}</p>}
            {open && <ActivityGroups approvals={approvals} history={history} connections={apps.connections ?? []} market={market} wallet={wallet} />}
          </div>
        </dialog>
      </>, document.body)}
    </>
  );
}
