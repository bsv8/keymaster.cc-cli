package connect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clidb "github.com/bsv8/keymaster.cc-cli/internal/database"
)

const (
	testWalletPub = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	testAppPub    = "02c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5"
	testAppPub2   = "0379be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
)

func successInput(pubkey, version, instance string) LaunchRecord {
	return LaunchRecord{
		AppPublicKeyHex:      pubkey,
		Network:              "test",
		WalletPublicKeyHex:   testWalletPub,
		CurrentVersion:       version,
		LastChannel:          "url",
		URL:                  "https://app.example/",
		LastCommitInstanceId: instance,
	}
}

func TestLaunchHistoryEnsureBuiltinIdempotent(t *testing.T) {
	store := NewLaunchHistoryStore(t.TempDir())
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	entries := []BuiltinEntry{
		{ID: "market", Name: "Market", URL: "https://market-test.bsv8.com"},
		{ID: "name", Name: "Name", URL: "https://name-test.bsv8.com"},
		{ID: "aunel", Name: "Aunel", URL: "https://aunel-test.bsv8.com"},
	}
	for i := 0; i < 2; i++ {
		if err := store.EnsureBuiltin("test", testWalletPub, entries); err != nil {
			t.Fatal(err)
		}
	}
	rows := store.List("test", testWalletPub)
	if len(rows) != 3 {
		t.Fatalf("want 3 built-in rows, got %+v", rows)
	}
	for _, r := range rows {
		if r.Type != LaunchTypeBuiltin || r.AppPublicKeyHex != "" || r.CurrentVersion != "" || r.SuccessCount != 0 {
			t.Fatalf("unbound built-in row malformed: %+v", r)
		}
		if r.LaunchURL() == "" || r.ConfigName == "" {
			t.Fatalf("built-in row missing config entry: %+v", r)
		}
	}
	// Config update replaces entry without duplicating the row.
	entries[0].URL = "https://firebat.int.popwu.com:8099"
	if err := store.EnsureBuiltin("test", testWalletPub, entries); err != nil {
		t.Fatal(err)
	}
	row, ok := store.GetByID("test", testWalletPub, "builtin:market")
	if !ok || row.ConfigURL != "https://firebat.int.popwu.com:8099" {
		t.Fatalf("config update mismatch: %+v %v", row, ok)
	}
	if got := store.List("test", testWalletPub); len(got) != 3 {
		t.Fatalf("rows after config update = %d", len(got))
	}
	// Other wallet scope is untouched.
	if got := store.List("test", testAppPub2); len(got) != 0 {
		t.Fatalf("other wallet leaked rows: %+v", got)
	}
}

func TestLaunchHistoryLegacyMigration(t *testing.T) {
	dir := t.TempDir()
	legacy := `[
  {"appPublicKeyHex":"` + testAppPub + `","network":"test","walletPublicKeyHex":"` + testWalletPub + `","currentVersion":"1.9.0","floorVersion":"1.9.0","lastChannel":"url","url":"https://app.example/","successCount":4,"lastSuccessAt":123},
  {"appPublicKeyHex":"` + testAppPub2 + `","network":"test","walletPublicKeyHex":"` + testWalletPub + `","floorVersion":"2.0.0","successCount":0,"lastSuccessAt":0,"removed":true}
]`
	if err := os.WriteFile(filepath.Join(dir, "launch-history.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewLaunchHistoryStore(dir)
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	rows := store.List("test", testWalletPub)
	if len(rows) != 1 || rows[0].ID != UsedRecordID(testAppPub) || rows[0].FloorVersion != "1.9.0" || rows[0].SuccessCount != 4 {
		t.Fatalf("migrated rows mismatch: %+v", rows)
	}
	if store.FloorViolated("test", testWalletPub, testAppPub, "1.8.0") != true {
		t.Fatal("floor not preserved")
	}
	// Next save drops removed rows and writes new shape.
	if err := store.RecordSuccess(successInput(testAppPub, "1.10.0", "inst-1")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "launch-history.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"removed": true`) || strings.Contains(string(raw), testAppPub2) {
		t.Fatalf("removed row still persisted: %s", raw)
	}
	if !strings.Contains(string(raw), `"type": "used"`) {
		t.Fatalf("new shape missing: %s", raw)
	}
}

func TestLaunchRecordSuccessFloorAndDedup(t *testing.T) {
	store := NewLaunchHistoryStore(t.TempDir())
	if err := store.RecordSuccess(successInput(testAppPub, "1.9.0", "inst-a")); err != nil {
		t.Fatal(err)
	}
	// Same instance commit does not recount.
	if err := store.RecordSuccess(successInput(testAppPub, "1.9.0", "inst-a")); err != nil {
		t.Fatal(err)
	}
	row, ok := store.Get("test", testWalletPub, testAppPub)
	if !ok || row.SuccessCount != 1 || row.FloorVersion != "1.9.0" {
		t.Fatalf("after first success: %+v", row)
	}
	if err := store.RecordSuccess(successInput(testAppPub, "1.10.0", "inst-b")); err != nil {
		t.Fatal(err)
	}
	row, _ = store.Get("test", testWalletPub, testAppPub)
	if row.SuccessCount != 2 || row.FloorVersion != "1.10.0" || row.CurrentVersion != "1.10.0" {
		t.Fatalf("after upgrade: %+v", row)
	}
	if !store.FloorViolated("test", testWalletPub, testAppPub, "1.9.0") {
		t.Fatal("1.9.0 must violate floor 1.10.0")
	}
}

func TestLaunchHistoryBuiltinBindingMerge(t *testing.T) {
	store := NewLaunchHistoryStore(t.TempDir())
	if err := store.EnsureBuiltin("test", testWalletPub, []BuiltinEntry{
		{ID: "market", Name: "Market", URL: "https://market-test.bsv8.com"},
	}); err != nil {
		t.Fatal(err)
	}
	// Ordinary use creates a used row first.
	for _, inst := range []string{"inst-1", "inst-2"} {
		if err := store.RecordSuccess(successInput(testAppPub, "1.9.0", inst)); err != nil {
			t.Fatal(err)
		}
	}
	// First built-in launch binds and merges into the built-in row.
	bind := successInput(testAppPub, "1.9.0", "inst-3")
	bind.BuiltinID = "market"
	if err := store.RecordSuccess(bind); err != nil {
		t.Fatal(err)
	}
	row, ok := store.GetByID("test", testWalletPub, "builtin:market")
	if !ok || row.Type != LaunchTypeBuiltin || row.AppPublicKeyHex != testAppPub {
		t.Fatalf("merged row mismatch: %+v %v", row, ok)
	}
	if row.SuccessCount != 3 || row.FloorVersion != "1.9.0" {
		t.Fatalf("merged counts/floor mismatch: %+v", row)
	}
	if rows := store.List("test", testWalletPub); len(rows) != 1 {
		t.Fatalf("duplicate rows after merge: %+v", rows)
	}
	if _, ok := store.GetByID("test", testWalletPub, UsedRecordID(testAppPub)); ok {
		t.Fatal("used row must be absorbed")
	}
	// Reopen bound row keeps identity checks by pubkey.
	if !store.FloorViolated("test", testWalletPub, testAppPub, "1.8.0") {
		t.Fatal("floor lost in merge")
	}
}

func TestLaunchHistoryBuiltinPubkeyConflict(t *testing.T) {
	store := NewLaunchHistoryStore(t.TempDir())
	if err := store.EnsureBuiltin("test", testWalletPub, []BuiltinEntry{
		{ID: "market", Name: "Market", URL: "https://market-test.bsv8.com"},
	}); err != nil {
		t.Fatal(err)
	}
	bind := successInput(testAppPub, "1.9.0", "inst-bind")
	bind.BuiltinID = "market"
	if err := store.RecordSuccess(bind); err != nil {
		t.Fatal(err)
	}
	// 已绑定 A 后，不同公钥 B 借内置提示不得覆盖绑定。
	evil := successInput(testAppPub2, "9.9.9", "inst-evil")
	evil.BuiltinID = "market"
	if err := store.RecordSuccess(evil); !errors.Is(err, ErrBuiltinPubkeyConflict) {
		t.Fatalf("conflict err = %v", err)
	}
	row, ok := store.GetByID("test", testWalletPub, "builtin:market")
	if !ok || row.AppPublicKeyHex != testAppPub || row.SuccessCount != 1 || row.FloorVersion != "1.9.0" || row.CurrentVersion != "1.9.0" {
		t.Fatalf("bound row mutated by conflict attempt: %+v", row)
	}
	if _, ok := store.GetByID("test", testWalletPub, UsedRecordID(testAppPub2)); ok {
		t.Fatal("conflicting pubkey created a used row")
	}
	// 同公钥正常更新仍可：计数推进、版本更新。
	again := successInput(testAppPub, "1.10.0", "inst-again")
	again.BuiltinID = "market"
	if err := store.RecordSuccess(again); err != nil {
		t.Fatal(err)
	}
	row, _ = store.GetByID("test", testWalletPub, "builtin:market")
	if row.SuccessCount != 2 || row.CurrentVersion != "1.10.0" || row.FloorVersion != "1.10.0" {
		t.Fatalf("same-pubkey update mismatch: %+v", row)
	}
	// 无提示的普通记录不受内置绑定影响。
	if err := store.RecordSuccess(successInput(testAppPub2, "1.0.0", "inst-plain")); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.GetByID("test", testWalletPub, UsedRecordID(testAppPub2)); !ok {
		t.Fatal("plain used row missing")
	}
}

func TestLaunchHistoryDeleteGuardAndRow(t *testing.T) {
	store := NewLaunchHistoryStore(t.TempDir())
	if err := store.RecordSuccess(successInput(testAppPub, "1.0.0", "inst-1")); err != nil {
		t.Fatal(err)
	}
	store.BeginDelete("test", testWalletPub, testAppPub)
	if err := store.RecordSuccess(successInput(testAppPub, "1.1.0", "inst-2")); !errors.Is(err, ErrAppDeleting) {
		t.Fatalf("guard err = %v", err)
	}
	if err := store.RecordPending(LaunchRecord{
		AppPublicKeyHex: testAppPub, Network: "test", WalletPublicKeyHex: testWalletPub,
		Pending: &LaunchPending{Version: "1.1.0", Channel: "files"},
	}); !errors.Is(err, ErrAppDeleting) {
		t.Fatalf("pending guard err = %v", err)
	}
	store.EndDelete("test", testWalletPub, testAppPub)
	deleted, err := store.DeleteRow("test", testWalletPub, UsedRecordID(testAppPub))
	if err != nil || !deleted {
		t.Fatalf("delete row = %v %v", deleted, err)
	}
	if _, ok := store.Get("test", testWalletPub, testAppPub); ok {
		t.Fatal("row resurrected after delete")
	}
	// Fresh legitimate use after deletion starts a new record (count from zero, floor reset).
	if err := store.RecordSuccess(successInput(testAppPub, "0.9.0", "inst-new")); err != nil {
		t.Fatal(err)
	}
	row, _ := store.Get("test", testWalletPub, testAppPub)
	if row.SuccessCount != 1 || row.FloorVersion != "0.9.0" {
		t.Fatalf("fresh row mismatch: %+v", row)
	}
}

func TestCleanupDeletedAppFailureRetainsRowManualRetry(t *testing.T) {
	dir := t.TempDir()
	shared, err := clidb.Open(context.Background(), filepath.Join(dir, "wallet.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shared.Close() }()
	mgr := NewManager(dir, dir, shared)
	if err := mgr.Load(); err != nil {
		t.Fatal(err)
	}
	for _, pub := range []string{testAppPub, testAppPub2} {
		if err := mgr.LaunchHistory().RecordSuccess(successInput(pub, "1.0.0", "inst-"+pub[:6])); err != nil {
			t.Fatal(err)
		}
		if _, _, err := mgr.Payments().Claim(PaymentRecord{
			Key: "pay-" + pub[:8], PaymentID: "p-" + pub[:8], AppPublicKeyHex: pub,
			OwnerPublicKeyHex: testWalletPub, Network: "test", Status: PaymentAccepted, Txid: "tx",
		}, 0); err != nil {
			t.Fatal(err)
		}
	}
	pdA := PendingDeletion{Network: "test", WalletPublicKey: testWalletPub, RecordID: UsedRecordID(testAppPub), AppPublicKeyHex: testAppPub}
	pdB := PendingDeletion{Network: "test", WalletPublicKey: testWalletPub, RecordID: UsedRecordID(testAppPub2), AppPublicKeyHex: testAppPub2}

	// 注入持久化失败：payments.json 变成目录后保存必失败。
	paymentsPath := filepath.Join(dir, "payments.json")
	if err := os.Remove(paymentsPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(paymentsPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mgr.CleanupDeletedApp(pdA); err == nil {
		t.Fatal("expected cleanup failure for A")
	}
	// 失败后 A 的主行保留（删除最后提交），且不落任何删除进度文件。
	if _, ok := mgr.LaunchHistory().GetByID("test", testWalletPub, pdA.RecordID); !ok {
		t.Fatal("row A deleted despite failed cleanup")
	}
	for _, name := range []string{"pending-deletions.json", "pending-deletion.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("deletion progress file %s must not exist", name)
		}
	}
	// 重启不自动续清：新 Manager Load 后 A 行仍在。
	mgr2 := NewManager(dir, dir, shared)
	if err := mgr2.Load(); err != nil {
		// Load 时付款重启收敛会尝试保存（目录注入下失败时 Load 可能报错）；
		// 恢复文件后重新 Load 验证无自动续清。
		if err := os.RemoveAll(paymentsPath); err != nil {
			t.Fatal(err)
		}
		mgr2 = NewManager(dir, dir, shared)
		if err := mgr2.Load(); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := mgr2.LaunchHistory().GetByID("test", testWalletPub, pdA.RecordID); !ok {
		t.Fatal("row A auto-deleted on restart; manual retry semantics broken")
	}
	// 修复持久化后 B 可先完成删除（A 的失败不阻塞 B）；已完成部分不回滚。
	if err := os.RemoveAll(paymentsPath); err != nil {
		t.Fatal(err)
	}
	if err := mgr2.CleanupDeletedApp(pdB); err != nil {
		t.Fatal(err)
	}
	if _, ok := mgr2.LaunchHistory().GetByID("test", testWalletPub, pdB.RecordID); ok {
		t.Fatal("row B remains after successful cleanup")
	}
	if _, ok := mgr2.LaunchHistory().GetByID("test", testWalletPub, pdA.RecordID); !ok {
		t.Fatal("row A lost after B cleanup")
	}
	// 用户重新点击删除（按当前行再次执行清理）完成 A。
	if err := mgr2.CleanupDeletedApp(pdA); err != nil {
		t.Fatal(err)
	}
	if _, ok := mgr2.LaunchHistory().GetByID("test", testWalletPub, pdA.RecordID); ok {
		t.Fatal("row A remains after manual retry")
	}
	if _, ok := mgr2.Payments().Get("pay-" + testAppPub[:8]); ok {
		t.Fatal("payment A remains after retry")
	}
	if _, ok := mgr2.Payments().Get("pay-" + testAppPub2[:8]); ok {
		t.Fatal("payment B remains after cleanup")
	}
}

func TestPaymentStoreDeleteByAppLateWriteIsolation(t *testing.T) {
	store := NewPaymentStore(t.TempDir())
	rec := PaymentRecord{
		Key: "k1", PaymentID: "p1", AppPublicKeyHex: testAppPub,
		OwnerPublicKeyHex: testWalletPub, Network: "test", Status: PaymentAccepted, Txid: "abc",
	}
	other := rec
	other.Key = "k2"
	other.AppPublicKeyHex = testAppPub2
	if _, _, err := store.Claim(rec, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Claim(other, 0); err != nil {
		t.Fatal(err)
	}
	n, err := store.DeleteByApp("test", testWalletPub, testAppPub)
	if err != nil || n != 1 {
		t.Fatalf("deleted %d err %v", n, err)
	}
	if _, ok := store.Get("k1"); ok {
		t.Fatal("payment record remains")
	}
	if _, ok := store.Get("k2"); !ok {
		t.Fatal("other app payment removed")
	}
	// 记录已删：旧快照条件写直接丢弃（ok=false），不复活记录。
	if ok, _, err := store.PutIfUnchanged("k1", rec, rec); err != nil || ok {
		t.Fatalf("late write after delete ok=%v err=%v", ok, err)
	}
	if _, ok := store.Get("k1"); ok {
		t.Fatal("late write resurrected deleted record")
	}
	// 删除后同键新申请（重新登录）可经 Claim 获得新 PaymentID；
	// 旧快照条件写因 PaymentID 不符被拒，不得覆盖新记录。
	fresh := rec
	fresh.PaymentID = "p2"
	fresh.Status = PaymentPending
	created, _, err := store.Claim(fresh, 0)
	if err != nil || !created {
		t.Fatalf("fresh claim created=%v err=%v", created, err)
	}
	if ok, _, err := store.PutIfUnchanged("k1", rec, rec); err != nil || ok {
		t.Fatalf("stale putIfUnchanged ok=%v err=%v", ok, err)
	}
	got, ok := store.Get("k1")
	if !ok || got.PaymentID != "p2" {
		t.Fatalf("fresh record = %+v ok=%v", got, ok)
	}
	// Other network scope untouched.
	if n, _ := store.DeleteByApp("main", testWalletPub, testAppPub2); n != 0 {
		t.Fatalf("cross-network delete removed %d", n)
	}
}

func TestActivityDeleteByApp(t *testing.T) {
	store := openTestActivityStore(t, t.TempDir())
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	mk := func(appKey string) ActivitySession {
		s := ActivitySession{
			ID: NewActivityID("activity-session"), AppKey: appKey, Origin: "https://app.example",
			WalletPublicKey: testWalletPub, Network: "test", StartedAt: now, Status: "ended",
		}
		if err := store.CreateSession(s); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateOperation(ActivityOperation{
			ID: NewActivityID("activity-op"), SessionID: s.ID, Kind: "call",
			Method: "cipher.encrypt", ReceivedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	target := mk(testAppPub)
	keep := mk(testAppPub2)
	unattributed := mk("")
	if err := store.DeleteByApp(testAppPub, testWalletPub, "test"); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.GetSession(target.ID); ok {
		t.Fatal("target session remains")
	}
	if _, ok := store.GetSession(keep.ID); !ok {
		t.Fatal("other app session removed")
	}
	if _, ok := store.GetSession(unattributed.ID); !ok {
		t.Fatal("unattributed session must be retained")
	}
}

func TestAppStateDeleteApp(t *testing.T) {
	dir := t.TempDir()
	state := NewAppState(dir)
	if err := state.Load(); err != nil {
		t.Fatal(err)
	}
	if err := state.GrantWithEvent(testAppPub, "intent.sign", HistoryEvent{AppKey: testAppPub, Origin: "https://app.example", Kind: "permission-granted"}); err != nil {
		t.Fatal(err)
	}
	if _, err := state.Append(HistoryEvent{AppKey: testAppPub2, Origin: "https://two.example", Kind: "connected"}); err != nil {
		t.Fatal(err)
	}
	if err := state.DeleteApp(testAppPub); err != nil {
		t.Fatal(err)
	}
	if has, err := state.Has(testAppPub, "intent.sign"); err != nil || has {
		t.Fatalf("permission remains: %v %v", has, err)
	}
	if got := state.List(testAppPub, 10); len(got) != 0 {
		t.Fatalf("events remain: %+v", got)
	}
	if got := state.List(testAppPub2, 10); len(got) != 1 {
		t.Fatalf("other app events removed: %+v", got)
	}
}

func TestQueueCancelByApp(t *testing.T) {
	queue := NewQueue()
	target := queue.CreateFull("auth-1", "req-1", "intent.sign", map[string]any{}, "https://app.example", nil, testAppPub)
	queue.CreateFull("auth-2", "req-2", "intent.sign", map[string]any{}, "https://two.example", nil, testAppPub2)
	cancelled := queue.CancelByApp(testAppPub)
	if len(cancelled) != 1 || cancelled[0].ID != target.ID {
		t.Fatalf("cancelled mismatch: %+v", cancelled)
	}
	got, ok := queue.Get(target.ID)
	if !ok || got.Status != "cancelled" {
		t.Fatalf("approval not cancelled: %+v %v", got, ok)
	}
	if items := queue.List(); len(items) != 1 || items[0].AppPublicKeyHex != testAppPub2 || items[0].Status != "pending" {
		t.Fatalf("other app approval affected: %+v", items)
	}
}

func TestQueueCancelByAppDropsExecutionResults(t *testing.T) {
	for _, state := range []string{"running", "done", "failed"} {
		t.Run(state, func(t *testing.T) {
			q := NewQueue()
			a := q.CreateFull("auth", "req", "intent.sign", nil, "https://app.example", nil, testAppPub)
			if _, _, err := q.Decide(a.ID, "approve"); err != nil {
				t.Fatal(err)
			}
			if _, ok := q.ClaimExecution(a.ID); !ok {
				t.Fatal("not claimed")
			}
			switch state {
			case "done":
				q.StoreResult(a.ID, "ok", map[string][]byte{"signature": {1}})
			case "failed":
				q.StoreError(a.ID, "failed", "failed")
			}
			q.CancelByApp(testAppPub)
			q.StoreResult(a.ID, "late", nil)
			if _, ok := q.Get(a.ID); ok {
				t.Fatal("deleted approval retained")
			}
			if _, _, _, _, ok := q.CompletedResult(a.ID); ok {
				t.Fatal("deleted approval result retained")
			}
		})
	}
}
