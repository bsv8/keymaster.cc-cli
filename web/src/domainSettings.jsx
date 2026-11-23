import React from 'react';

export function DomainSettings({ servers, onChange }) {
  function edit(index, patch) {
    onChange(servers.map((server, i) => i === index ? { ...server, ...patch } : server));
  }

  return <>
    <h3>域名服务</h3>
    <fieldset className="card">
      <legend>BSV8（内置默认）</legend>
      <span>.bsv8</span>
    </fieldset>
    {servers.map((server, index) => (
      <fieldset key={index} className="card">
        <legend>域名服务 {index + 1}</legend>
        <div className="formgrid">
          <label>服务 ID
            <input value={server.id} required maxLength={64} pattern="[A-Za-z0-9_\-]+" onChange={e => edit(index, { id: e.target.value })} />
          </label>
          <label>显示名称
            <input value={server.name} required onChange={e => edit(index, { name: e.target.value })} />
          </label>
          <label>网络
            <select value={server.network} onChange={e => edit(index, { network: e.target.value })}>
              <option value="main">Mainnet</option>
              <option value="test">Testnet</option>
            </select>
          </label>
          <label>服务基址
            <input type="url" value={server.baseUrl} required placeholder="https://" onChange={e => edit(index, { baseUrl: e.target.value })} />
          </label>
        </div>
        <div className="row">
          {server.suffixes?.length > 0 && <span>{server.suffixes.map(suffix => '.' + suffix).join('、')}</span>}
          {server.suffixes?.length > 0 && <button type="button" className="ghost" onClick={() => edit(index, { suffixes: undefined })}>重新读取后缀</button>}
          <button type="button" className="ghost" onClick={() => onChange(servers.filter((_, i) => i !== index))}>移除</button>
        </div>
      </fieldset>
    ))}
    <button type="button" className="ghost" onClick={() => {
      onChange([...servers, { id: '', name: '', baseUrl: '', network: 'main' }]);
    }}>添加域名服务</button>
  </>;
}
