package connect

import "strings"

// PendingDeletion 标识一次完整删除的作用域（网络/钱包/行标识/公钥）。
// 不持久化：删除失败保留 App 主行，用户重新点击删除时按当前行重新执行；
// 启动/解锁不自动续清，不生成删除进度文件。
type PendingDeletion struct {
	Network         string `json:"network"`
	WalletPublicKey string `json:"walletPublicKey"`
	RecordID        string `json:"recordId"`
	AppPublicKeyHex string `json:"appPublicKeyHex"`
	CreatedAt       int64  `json:"createdAt"`
}

// CleanupDeletedApp 执行完整删除的持久清理步骤（幂等，可由用户重新点击重试）：
// 串行区撤销授权/取消待批/清许可与历史，关闭内存连接与令牌，
// 删除付款与活动；仅当必需步骤全部成功后才删除启动记录（最后提交）。
// 失败保留主行与版本下限，已完成部分不回滚；进程内删除守卫退出必释放。
func (m *Manager) CleanupDeletedApp(pd PendingDeletion) error {
	pubkey := pd.AppPublicKeyHex
	var firstErr error
	note := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	m.launchHistory.BeginDelete(pd.Network, pd.WalletPublicKey, pubkey)
	defer m.launchHistory.EndDelete(pd.Network, pd.WalletPublicKey, pubkey)
	m.SerializedAuthChange(func() {
		m.queue.CancelByApp(pubkey)
		// 无授权记录是已达成的幂等状态，不作为清理失败。
		if err := m.auth.RevokeApp(pubkey); err != nil && !strings.Contains(err.Error(), "授权不存在") {
			note(err)
		}
		note(m.apps.DeleteApp(pubkey))
	})
	if m.conns != nil {
		m.conns.CloseByApp(pubkey)
	}
	m.launch.InvalidateApp(pubkey)
	if _, err := m.payments.DeleteByApp(pd.Network, pd.WalletPublicKey, pubkey); err != nil {
		note(err)
	}
	if err := m.activity.DeleteByApp(pubkey, pd.WalletPublicKey, pd.Network); err != nil {
		note(err)
	}
	if firstErr == nil {
		if _, err := m.launchHistory.DeleteRow(pd.Network, pd.WalletPublicKey, pd.RecordID); err != nil {
			note(err)
		}
	}
	return firstErr
}
