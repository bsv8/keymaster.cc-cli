// 启动器记录 -> 工作区启动目标（URL 或 Files 沙箱）。
export function launcherLaunchTarget(record, preferredChannel) {
  const channel = preferredChannel && (preferredChannel === 'files' ? record.manifestSeedHashHex : record.url) ? preferredChannel : record.channel;
  if (channel === 'files' && record.manifestSeedHashHex) {
    return { kind: 'files', manifestSeedHashHex: record.manifestSeedHashHex, expectedAppPublicKeyHex: record.appPublicKeyHex, title: record.name || record.appPublicKeyHex, testId: 'sandbox-app-frame' };
  }
  if (record.url) {
    return { kind: 'url', url: record.url, expectedAppPublicKeyHex: record.appPublicKeyHex, title: record.name || record.url };
  }
  if (record.manifestSeedHashHex) {
    return { kind: 'files', manifestSeedHashHex: record.manifestSeedHashHex, expectedAppPublicKeyHex: record.appPublicKeyHex, title: record.name || record.appPublicKeyHex, testId: 'sandbox-app-frame' };
  }
  return { kind: 'url', url: record.url, expectedAppPublicKeyHex: record.appPublicKeyHex, title: record.name || record.appPublicKeyHex };
}
