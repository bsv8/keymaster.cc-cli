// 启动器记录 -> 工作区启动目标（URL 或 Files 沙箱）。
// 目标只来自后台 App 表记录（完整签名路径保留）；无有效入口返回 null。
export function launcherLaunchTarget(record, preferredChannel) {
  if (!record) return null;
  const filesTarget = record.manifestSeedHashHex ? {
    kind: 'files', manifestSeedHashHex: record.manifestSeedHashHex,
    recordId: record.id, expectedAppPublicKeyHex: record.appPublicKeyHex,
    title: record.name || record.appPublicKeyHex, testId: 'sandbox-app-frame',
  } : null;
  const urlTarget = record.url ? {
    kind: 'url', url: record.url, recordId: record.id,
    expectedAppPublicKeyHex: record.appPublicKeyHex, title: record.name || record.url,
  } : null;
  if (preferredChannel === 'files' && filesTarget) return filesTarget;
  if (preferredChannel === 'url' && urlTarget) return urlTarget;
  if (record.channel === 'files' && filesTarget) return filesTarget;
  if (record.channel === 'url' && urlTarget) return urlTarget;
  return urlTarget || filesTarget;
}
