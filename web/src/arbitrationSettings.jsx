import { useEffect, useRef, useState } from 'react';
import { getClient } from './client.js';
import { t } from './i18n.js';

function ArbitrationServiceRow({ endpoint }) {
  const request = useRef(null);
  const [testing, setTesting] = useState(false);
  const [info, setInfo] = useState(null);
  const [error, setError] = useState('');
  useEffect(() => () => request.current?.abort(), []);

  async function test() {
    if (request.current) return;
    const controller = new AbortController();
    request.current = controller;
    setTesting(true);
    setInfo(null);
    setError('');
    try {
      const client = await getClient();
      const result = await client.call({ signal: controller.signal }, 'settings.arbitration.test', {
        publicKeyHex: endpoint.publicKeyHex, address: endpoint.address,
      });
      if (!controller.signal.aborted) setInfo(result);
    } catch (error) {
      if (!controller.signal.aborted) setError(String(error?.message || error));
    } finally {
      request.current = null;
      if (!controller.signal.aborted) setTesting(false);
    }
  }

  return <div>
    <div className="row">
      <strong>{endpoint.name || endpoint.publicKeyHex}</strong>
      <button type="button" className="ghost" disabled={testing} onClick={() => void test()}>
        {t(testing ? '测试中…' : '测试仲裁服务')}
      </button>
    </div>
    <p className="mono" style={{ overflowWrap: 'anywhere' }}>{endpoint.publicKeyHex}</p>
    <p className="mono" style={{ overflowWrap: 'anywhere' }}>{endpoint.address}</p>
    {info && <p role="status">{t('连接正常，费率已验证。基础费 {base} 聪 + 每条 {perItem} 聪。', { base: info.baseSat, perItem: info.perItemSat })}</p>}
    {error && <p role="alert" className="error">{t('仲裁服务测试失败。{error}', { error })}</p>}
  </div>;
}

export function ArbitrationSettings() {
  const [directory, setDirectory] = useState({ services: null, error: '' });
  useEffect(() => {
    const controller = new AbortController();
    void (async () => {
      try {
        const client = await getClient();
        const { services } = await client.call({ signal: controller.signal }, 'settings.arbitration.list');
        if (!controller.signal.aborted) setDirectory({ services, error: '' });
      } catch (error) {
        if (!controller.signal.aborted) setDirectory({ services: null, error: String(error?.message || error) });
      }
    })();
    return () => controller.abort();
  }, []);

  return <section>
    <h3>{t('仲裁服务')}</h3>
    {directory.error && <p role="alert" className="error">{directory.error}</p>}
    {!directory.error && !directory.services && <p role="status">{t('加载中…')}</p>}
    {directory.services?.length === 0 && <p>{t('尚未配置仲裁服务。')}</p>}
    {directory.services?.map(endpoint => (
      <ArbitrationServiceRow key={JSON.stringify([endpoint.publicKeyHex, endpoint.address])} endpoint={endpoint} />
    ))}
  </section>;
}
