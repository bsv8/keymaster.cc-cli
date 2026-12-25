package daemon

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv8/keymaster.cc-cli/internal/connect"
	"github.com/bsv8/keymaster.cc-cli/internal/wallet"
	"github.com/bsv8/keymaster.cc-cli/internal/woc"
)

type fakeChain struct{ utxos []woc.UTXO }

func (f fakeChain) ListUnspent(context.Context, string) ([]woc.UTXO, error) {
	return f.utxos, nil
}
func (f fakeChain) Broadcast(context.Context, string) (string, error) {
	return strings.Repeat("b", 64), nil
}

const (
	releaseTestOwner = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	releaseTestApp   = "02c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5"
)

func newReleaseTestWallet(t *testing.T) *wallet.Wallet {
	t.Helper()
	priv := make([]byte, 32)
	for i := range priv {
		priv[i] = byte(i + 1)
	}
	w, err := wallet.New(fakeChain{utxos: []woc.UTXO{
		{TxID: strings.Repeat("a", 64), Vout: 0, Value: 100000, Height: 600000},
	}}, wallet.Options{Network: "test", PrivateKey: priv, FeeRateSatoshisPerKb: 1000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func testOutput(t *testing.T) wallet.Output {
	t.Helper()
	lockingBytes, err := hex.DecodeString("76a914" + strings.Repeat("11", 20) + "88ac")
	if err != nil {
		t.Fatal(err)
	}
	locking := script.NewFromBytes(lockingBytes)
	if locking == nil {
		t.Fatal("locking script invalid")
	}
	return wallet.Output{Satoshis: 1000, LockingScript: locking}
}

// stagePendingPayment 冻结一笔付款并落 pending 记录与可见审批（复刻真实入队状态）。
func stagePendingPayment(t *testing.T, d *Daemon, w *wallet.Wallet, key string) {
	t.Helper()
	ctx := context.Background()
	prepared, err := w.PrepareUnsigned(ctx, []wallet.Output{testOutput(t)}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	approval := d.connectMgr.Queue().CreateStagedFull("auth-1", "req-1", "payment.pay",
		map[string]any{"paymentKey": key, "clientRequestId": "r-1"}, "https://app.example", nil, releaseTestApp)
	if _, ok := d.connectMgr.Queue().Publish(approval.ID); !ok {
		t.Fatal("approval publish failed")
	}
	rec := connect.PaymentRecord{
		Key: key, PaymentID: "pay-release-1", ClientRequestID: "r-1",
		AppPublicKeyHex: releaseTestApp, OwnerPublicKeyHex: releaseTestOwner,
		Network: "test", Status: connect.PaymentPending, ApprovalID: approval.ID,
	}
	if _, _, err := d.connectMgr.Payments().Claim(rec, 0); err != nil {
		t.Fatal(err)
	}
	released := false
	d.putHeld(rec.PaymentID, &heldPayment{prepared: prepared, wallet: w, release: func() { released = true }})
	t.Cleanup(func() {
		if !released {
			// 失败路径保留 held 时兜底释放，避免共享钱包池污染其它用例（同进程独立实例无实际影响）。
			_ = w.ReleasePrepared(prepared)
		}
	})
}

// 删除 App 时待审批付款必须释放冻结：审批取消、held 清除、资金可立即再冻结，
// 且在删除清理删除付款记录之前完成。
func TestReleaseFrozenPaymentsForAppDelete(t *testing.T) {
	d := newActivityTestDaemon(t)
	w := newReleaseTestWallet(t)
	stagePendingPayment(t, d, w, "key-release-1")

	if err := d.releaseFrozenPaymentsForAppDelete("test", releaseTestOwner, releaseTestApp); err != nil {
		t.Fatal(err)
	}
	rec, ok := d.connectMgr.Payments().Get("key-release-1")
	if !ok || rec.Status != connect.PaymentPending {
		t.Fatalf("record must survive release step: %+v ok=%v", rec, ok)
	}
	ap, ok := d.connectMgr.Queue().Get(rec.ApprovalID)
	if !ok || ap.Status != "cancelled" {
		t.Fatalf("approval not cancelled: %+v ok=%v", ap, ok)
	}
	if _, held := d.getHeld(rec.PaymentID); held {
		t.Fatal("held payment remains after release")
	}
	// 冻结已释放：同一 UTXO 可立即再次冻结（无需重启）。
	if _, err := w.PrepareUnsigned(context.Background(), []wallet.Output{testOutput(t)}, 1000); err != nil {
		t.Fatalf("funds not reusable after release: %v", err)
	}
	// 随后完整清理删除付款记录。
	if err := d.connectMgr.CleanupDeletedApp(connect.PendingDeletion{
		Network: "test", WalletPublicKey: releaseTestOwner,
		RecordID: "app:release-1", AppPublicKeyHex: releaseTestApp,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.connectMgr.Payments().Get("key-release-1"); ok {
		t.Fatal("payment record remains after cleanup")
	}
}

// 释放失败必须返回错误并保留 held 与付款记录，供手动重试。
func TestReleaseFrozenPaymentsForAppDeleteFailureRetainsHeld(t *testing.T) {
	d := newActivityTestDaemon(t)
	w := newReleaseTestWallet(t)
	stagePendingPayment(t, d, w, "key-release-2")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	err := d.releaseFrozenPaymentsForAppDelete("test", releaseTestOwner, releaseTestApp)
	if err == nil {
		t.Fatal("expected release failure")
	}
	if _, held := d.getHeld("pay-release-1"); !held {
		t.Fatal("held must be retained after failed release for retry")
	}
	if _, ok := d.connectMgr.Payments().Get("key-release-2"); !ok {
		t.Fatal("payment record must be retained after failed release")
	}
}

func TestDeleteDuringPaymentExecutionKeepsReplacement(t *testing.T) {
	d := newActivityTestDaemon(t)
	w := newReleaseTestWallet(t)
	const key = "reused-key"
	stagePendingPayment(t, d, w, key)
	rec, _ := d.connectMgr.Payments().Get(key)
	q := d.connectMgr.Queue()
	if _, _, err := q.Decide(rec.ApprovalID, "approve"); err != nil {
		t.Fatal(err)
	}
	claimed, original, held, ok := d.claimApprovalExecution(rec.ApprovalID)
	if !ok {
		t.Fatal("execution not claimed")
	}
	if held == nil || original.PaymentID != rec.PaymentID {
		t.Fatal("missing frozen payment")
	}
	if err := d.releaseFrozenPaymentsForAppDelete("test", releaseTestOwner, releaseTestApp); err != nil {
		t.Fatal(err)
	}
	if err := d.connectMgr.CleanupDeletedApp(connect.PendingDeletion{
		Network: "test", WalletPublicKey: releaseTestOwner, RecordID: "app:release-1", AppPublicKeyHex: releaseTestApp,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Get(claimed.ID); ok {
		t.Fatal("running approval still visible")
	}
	replacement := rec
	replacement.PaymentID = "new-payment"
	replacement.ApprovalID = "new-approval"
	if _, _, err := d.connectMgr.Payments().Claim(replacement, 0); err != nil {
		t.Fatal(err)
	}
	next := &heldPayment{}
	d.putHeld(replacement.PaymentID, next)
	if _, _, e := d.execPaymentApproved(context.Background(), claimed, original, held); e == nil {
		t.Fatal("revoked authorization executed")
	}
	q.StoreError(claimed.ID, "late", "late")
	if _, ok := q.Get(claimed.ID); ok {
		t.Fatal("late approval restored")
	}
	if got, _ := d.getHeld(replacement.PaymentID); got != next {
		t.Fatal("replacement reservation removed")
	}
	if got, ok := d.connectMgr.Payments().Get(key); !ok || got.PaymentID != replacement.PaymentID || got.Status != connect.PaymentPending {
		t.Fatalf("replacement changed: %+v", got)
	}
	if _, err := w.PrepareUnsigned(context.Background(), []wallet.Output{testOutput(t)}, 1000); err != nil {
		t.Fatalf("old unsigned reservation leaked: %v", err)
	}
}
