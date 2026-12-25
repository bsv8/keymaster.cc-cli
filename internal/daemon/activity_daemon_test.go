package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/bsv8/keymaster.cc-cli/internal/connect"
	clidb "github.com/bsv8/keymaster.cc-cli/internal/database"
)

func newActivityTestDaemon(t *testing.T) *Daemon {
	t.Helper()
	dir := t.TempDir()
	shared, err := clidb.Open(context.Background(), filepath.Join(dir, "wallet.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shared.Close() })
	mgr := connect.NewManager(filepath.Join(dir, "protocol"), filepath.Join(dir, "apps"), shared)
	mgr.SetGeneration("test-generation")
	if err := mgr.Load(); err != nil {
		t.Fatal(err)
	}
	return &Daemon{connectMgr: mgr}
}

const testOpUUID = "11111111-2222-4333-8444-555555555555"
const testOpUUID2 = "22222222-3333-4444-8555-666666666666"

func beginTestOperation(t *testing.T, d *Daemon, session connect.ActivitySession, requestID, method, opID string) connect.ActivityOperation {
	t.Helper()
	attachments := map[string][]byte{
		"activityRequestMessage": []byte(`{"v":1,"type":"request","id":"` + requestID + `","method":"` + method + `"}`),
	}
	if opID != "" {
		attachments["activityOperationId"] = []byte(opID)
	}
	op, err := d.beginActivityOperation(session, requestID, method, attachments)
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func TestHandleActivityResultExactOperation(t *testing.T) {
	d := newActivityTestDaemon(t)
	store := d.activityStore()
	session, err := d.createActivitySession(connect.ActivitySession{Origin: "https://app.example", Status: "connected"})
	if err != nil {
		t.Fatal(err)
	}
	op := beginTestOperation(t, d, session, "req-1", "cipher.encrypt", testOpUUID)
	result := []byte(`{"v":1,"type":"result","id":"req-1","ok":true,"result":{"nonce":"aa"}}`)
	attachments := map[string][]byte{
		"activityOperationId":   []byte(testOpUUID),
		"activityResultMessage": result,
	}
	if _, perr := d.handleActivityResult("https://app.example", attachments); perr != nil {
		t.Fatal(perr)
	}
	got, ok := store.GetOperation(op.ID)
	if !ok || got.Outcome != "succeeded" || len(got.ResultMessage) == 0 || len(got.RequestMessage) == 0 {
		t.Fatalf("operation after result mismatch: %+v ok=%v", got, ok)
	}
	// 重复回填幂等：同报文再次回传不重复累计、状态不变。
	if _, perr := d.handleActivityResult("https://app.example", attachments); perr != nil {
		t.Fatal(perr)
	}
	again, _ := store.GetOperation(op.ID)
	if again.Outcome != "succeeded" {
		t.Fatalf("duplicate report changed outcome: %+v", again)
	}
	// 不同终态的重复回填不得覆盖已确定终态。
	conflict := map[string][]byte{
		"activityOperationId":   []byte(testOpUUID),
		"activityResultMessage": []byte(`{"v":1,"type":"result","id":"req-1","ok":false,"error":{"code":"internal_error","message":"boom"}}`),
	}
	if _, perr := d.handleActivityResult("https://app.example", conflict); perr != nil {
		t.Fatal(perr)
	}
	afterConflict, _ := store.GetOperation(op.ID)
	if afterConflict.Outcome != "succeeded" {
		t.Fatalf("conflicting report overwrote outcome: %+v", afterConflict)
	}
}

func TestHandleActivityResultSameRequestIDDifferentSessions(t *testing.T) {
	d := newActivityTestDaemon(t)
	store := d.activityStore()
	s1, _ := d.createActivitySession(connect.ActivitySession{Origin: "https://a.example", Status: "connected"})
	s2, _ := d.createActivitySession(connect.ActivitySession{Origin: "https://b.example", Status: "connected"})
	op1 := beginTestOperation(t, d, s1, "001", "cipher.encrypt", testOpUUID)
	op2 := beginTestOperation(t, d, s2, "001", "cipher.decrypt", testOpUUID2)
	// 会话 B 的结果晚到：只能更新会话 B 的操作，不能按请求 ID 串到会话 A。
	attachments := map[string][]byte{
		"activityOperationId":   []byte(testOpUUID2),
		"activityResultMessage": []byte(`{"v":1,"type":"result","id":"001","ok":true,"result":{"content":"x"}}`),
	}
	if _, perr := d.handleActivityResult("https://b.example", attachments); perr != nil {
		t.Fatal(perr)
	}
	got1, _ := store.GetOperation(op1.ID)
	got2, _ := store.GetOperation(op2.ID)
	if got1.Outcome != "" {
		t.Fatalf("session A operation was overwritten: %+v", got1)
	}
	if got2.Outcome != "succeeded" || got2.SessionID != s2.ID {
		t.Fatalf("session B operation mismatch: %+v", got2)
	}
}

func TestHandleActivityResultErrorReceiptAndMissingID(t *testing.T) {
	d := newActivityTestDaemon(t)
	store := d.activityStore()
	session, _ := d.createActivitySession(connect.ActivitySession{Origin: "https://app.example", Status: "connected"})
	op := beginTestOperation(t, d, session, "req-err", "cipher.decrypt", testOpUUID)
	// 无操作 ID 的回填被丢弃（禁止猜测关联）。
	missing := map[string][]byte{
		"activityResultMessage": []byte(`{"v":1,"type":"result","id":"req-err","ok":false,"error":{"code":"decrypt_failed","message":"bad"}}`),
	}
	if _, perr := d.handleActivityResult("https://app.example", missing); perr != nil {
		t.Fatal(perr)
	}
	got, _ := store.GetOperation(op.ID)
	if got.Outcome != "" || len(got.ResultMessage) != 0 {
		t.Fatalf("missing-ID report was applied: %+v", got)
	}
	// 业务错误回执完整保存（失败路径同样携带操作 ID）。
	withID := map[string][]byte{
		"activityOperationId":   []byte(testOpUUID),
		"activityResultMessage": []byte(`{"v":1,"type":"result","id":"req-err","ok":false,"error":{"code":"decrypt_failed","message":"bad"}}`),
	}
	if _, perr := d.handleActivityResult("https://app.example", withID); perr != nil {
		t.Fatal(perr)
	}
	got, _ = store.GetOperation(op.ID)
	if got.Outcome != "failed" || len(got.ResultMessage) == 0 {
		t.Fatalf("error receipt not recorded: %+v", got)
	}
	if got.Facts == nil || got.Facts["errorCode"] != "decrypt_failed" {
		t.Fatalf("error code fact missing: %+v", got.Facts)
	}
}

func TestSyncPaymentActivityAndReconcile(t *testing.T) {
	d := newActivityTestDaemon(t)
	store := d.activityStore()
	session, _ := d.createActivitySession(connect.ActivitySession{Origin: "https://app.example", Status: "connected"})
	op := beginTestOperation(t, d, session, "pay-1", "payment.pay", testOpUUID)
	rec := connect.PaymentRecord{
		Key: "pay-key-1", PaymentID: "pay-1", ClientRequestID: "pay-1", Origin: "https://app.example",
		Status: connect.PaymentUnknown, FeeSats: 86,
		Outputs:             []connect.PaymentOutput{{Amount: 1000, Script: "6a03aabbcc"}},
		ActivityOperationID: op.ID,
		ActivityTotalSats:   "1086",
	}
	d.syncPaymentActivity(rec)
	got, _ := store.GetOperation(op.ID)
	if got.Facts["paymentPendingSats"] != "1086" || got.Facts["paymentTotalSats"] != nil {
		t.Fatalf("unknown status facts mismatch: %+v", got.Facts)
	}
	// 后续确认已被接受：待核实转实际支出（同一操作、原会话归属）。
	rec.Status = connect.PaymentAccepted
	d.syncPaymentActivity(rec)
	got, _ = store.GetOperation(op.ID)
	if got.Facts["paymentTotalSats"] != "1086" || got.Facts["paymentPendingSats"] != nil {
		t.Fatalf("accepted status facts mismatch: %+v", got.Facts)
	}
	// 重复同步幂等。
	d.syncPaymentActivity(rec)
	got, _ = store.GetOperation(op.ID)
	if got.Facts["paymentTotalSats"] != "1086" {
		t.Fatalf("repeat sync changed facts: %+v", got.Facts)
	}
	// 启动校正：手工写坏派生事实后，reconcile 按付款记录当前状态修复。
	if _, err := json.Marshal(got.Facts); err != nil {
		t.Fatal(err)
	}
	got.Facts = map[string]any{"paymentPendingSats": "999"}
	if err := store.ModifyOperation(got.ID, func(row *connect.ActivityOperation) bool { *row = got; return true }); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.connectMgr.Payments().Claim(rec, 0); err != nil {
		t.Fatal(err)
	}
	d.reconcilePaymentActivity()
	fixed, _ := store.GetOperation(op.ID)
	if fixed.Facts["paymentTotalSats"] != "1086" || fixed.Facts["paymentPendingSats"] != nil {
		t.Fatalf("reconcile did not fix facts: %+v", fixed.Facts)
	}
}

func TestBeginActivityOperationRejectsInvalidSnapshotAndID(t *testing.T) {
	d := newActivityTestDaemon(t)
	session, _ := d.createActivitySession(connect.ActivitySession{Origin: "https://app.example", Status: "establishing"})
	if _, err := d.beginActivityOperation(session, "r1", "connect.login", map[string][]byte{}); err == nil {
		t.Fatal("missing snapshot accepted")
	}
	if _, err := d.beginActivityOperation(session, "r2", "connect.login", map[string][]byte{
		"activityRequestMessage": []byte(`{"v":1,"type":"request","method":"connect.login","id":"r2"}`),
		"activityOperationId":    []byte("not-a-uuid"),
	}); err == nil {
		t.Fatal("invalid operation id accepted")
	}
}

func TestActivityReceiptPreservesDecision(t *testing.T) {
	for _, tc := range []struct{ decision, code string }{{"canceled", "cancelled"}, {"rejected", "user-rejected"}, {"canceled", "timeout"}} {
		t.Run(tc.code, func(t *testing.T) {
			d := newActivityTestDaemon(t)
			session, err := d.createActivitySession(connect.ActivitySession{Origin: "https://app.example", Status: "connected"})
			if err != nil {
				t.Fatal(err)
			}
			op := beginTestOperation(t, d, session, "001", "intent.sign", testOpUUID)
			d.finishActivityOperation(op, tc.decision, map[string]any{"errorCode": tc.code})
			store := d.activityStore()
			before, _ := store.GetOperation(op.ID)
			raw := []byte(`{"type":"result","id":"001","ok":false,"error":{"code":"user_rejected"}}`)
			report := map[string][]byte{"activityOperationId": []byte(op.ID), "activityResultMessage": raw}
			for range 2 {
				if _, err := d.handleActivityResult(session.Origin, report); err != nil {
					t.Fatal(err)
				}
			}
			report["activityResultMessage"] = []byte(`{"type":"result","id":"001","ok":false,"error":{"code":"user_rejected","message":"different"}}`)
			d.handleActivityResult(session.Origin, report)
			after, _ := store.GetOperation(op.ID)
			if string(after.ResultMessage) != string(raw) || after.Outcome != tc.decision || after.Facts["errorCode"] != tc.code || after.FinishedAt != before.FinishedAt {
				t.Fatalf("decision or wire receipt changed: %+v", after)
			}
		})
	}
}

func TestActivityNoImplicitOperation(t *testing.T) {
	d := newActivityTestDaemon(t)
	session, err := d.createActivitySession(connect.ActivitySession{Origin: "https://app.example", Status: "connected"})
	if err != nil {
		t.Fatal(err)
	}
	report := map[string][]byte{"activityRequestMessage": []byte(`{"type":"request","method":"identity.get","id":"001"}`), "activityResultMessage": []byte(`{"type":"result","id":"001","ok":false}`)}
	if _, err := d.beginActivityOperation(session, "001", "identity.get", report); err == nil {
		t.Fatal("missing operation ID accepted")
	}
	report["activityOperationId"] = []byte(testOpUUID)
	d.handleActivityResult(session.Origin, report)
	if _, ok := d.activityStore().GetOperation(testOpUUID); ok {
		t.Fatal("receipt created an operation")
	}
}
