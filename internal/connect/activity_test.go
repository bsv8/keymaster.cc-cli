package connect

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clidb "github.com/bsv8/keymaster.cc-cli/internal/database"
)

func openTestActivityStore(t *testing.T, dir string) *ActivityStore {
	t.Helper()
	shared, err := clidb.Open(context.Background(), filepath.Join(dir, "wallet.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shared.Close() })
	return NewActivityStore(shared)
}

func TestActivityStoreSessionOperations(t *testing.T) {
	store := openTestActivityStore(t, t.TempDir())
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	started := time.Now().UnixMilli()
	session := ActivitySession{
		ID: NewActivityID("activity-session"), Origin: "https://app.example",
		StartedAt: started, Status: "establishing",
	}
	if err := store.CreateSession(session); err != nil {
		t.Fatal(err)
	}
	op := ActivityOperation{
		ID: NewActivityID("activity-op"), SessionID: session.ID, Kind: "call",
		RequestID: "req-1", Method: "connect.login", ReceivedAt: started,
		RequestMessage: json.RawMessage(`{"v":1,"type":"request","method":"connect.login"}`),
	}
	if err := store.CreateOperation(op); err != nil {
		t.Fatal(err)
	}
	// 登录成功且实际生成 loginProof：计一次身份签名（重复回填幂等）。
	opLogin, ok := store.GetOperation(op.ID)
	if !ok {
		t.Fatal("login operation missing")
	}
	opLogin.Outcome = "succeeded"
	opLogin.Facts = map[string]any{"loginProof": true}
	if err := store.ModifyOperation(opLogin.ID, func(row *ActivityOperation) bool { *row = opLogin; return true }); err != nil {
		t.Fatal(err)
	}
	if err := store.ModifyOperation(opLogin.ID, func(row *ActivityOperation) bool { *row = opLogin; return true }); err != nil {
		t.Fatal(err)
	}
	// 会话回填后更新：验证身份 + 绑定 + 状态。
	session.AppKey = "02" + "11"
	session.AppName = "Example"
	session.BindingID = "binding-1"
	session.AuthorizationID = "auth-1"
	session.WalletPublicKey = "02" + "22"
	session.Network = "test"
	session.Status = "connected"
	if err := store.UpdateSession(session); err != nil {
		t.Fatal(err)
	}
	got, ok := store.OpenSessionByBinding("binding-1")
	if !ok || got.ID != session.ID || got.AppKey != session.AppKey {
		t.Fatalf("session by binding mismatch: %+v %v", got, ok)
	}

	op2 := ActivityOperation{
		ID: NewActivityID("activity-op"), SessionID: session.ID, Kind: "call",
		RequestID: "req-2", Method: "payment.pay", ReceivedAt: started + 10,
		ApprovalID: "approval-1",
		Facts:      map[string]any{"paymentTotalSats": "1500"},
	}
	if err := store.CreateOperation(op2); err != nil {
		t.Fatal(err)
	}
	byApproval, ok := store.OperationByApproval("approval-1")
	if !ok || byApproval.ID != op2.ID {
		t.Fatalf("operation by approval mismatch: %+v %v", byApproval, ok)
	}
	byApproval.Outcome = "succeeded"
	byApproval.FinishedAt = started + 20
	byApproval.ResultMessage = json.RawMessage(`{"ok":true}`)
	if err := store.ModifyOperation(byApproval.ID, func(row *ActivityOperation) bool { *row = byApproval; return true }); err != nil {
		t.Fatal(err)
	}

	sessions, next, err := store.ListSessions(session.AppKey, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if next != "" || len(sessions) != 1 {
		t.Fatalf("sessions page mismatch: %d next=%q", len(sessions), next)
	}
	if sessions[0].OperationCount != 2 || sessions[0].SpendSats != "1500" || sessions[0].PendingSats != "0" || sessions[0].SignCount != 1 {
		t.Fatalf("session stats mismatch: %+v", sessions[0])
	}

	ops, _, err := store.ListOperations(session.ID, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 2 || ops[0].RequestID != "req-1" || ops[1].RequestID != "req-2" {
		t.Fatalf("operations order mismatch: %+v", ops)
	}
	// 第二层摘要不含报文正文。
	if len(ops[0].RequestMessage) != 0 {
		t.Fatal("operations list leaked request message")
	}
	detail, ok := store.GetOperation(op.ID)
	if !ok || len(detail.RequestMessage) == 0 {
		t.Fatalf("operation detail missing message: %+v %v", detail, ok)
	}

	// 分页游标可继续翻页且不重复。
	page1, cursor, err := store.ListOperations(session.ID, "", 1)
	if err != nil || len(page1) != 1 || cursor == "" {
		t.Fatalf("page1 mismatch: %d cursor=%q err=%v", len(page1), cursor, err)
	}
	page2, _, err := store.ListOperations(session.ID, cursor, 1)
	if err != nil || len(page2) != 1 || page2[0].ID == page1[0].ID {
		t.Fatalf("page2 mismatch: %+v err=%v", page2, err)
	}

	// 结束会话后按授权不再返回打开会话。
	if err := store.EndSessionsByAuthorization("auth-1", "logout", started+100); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.OpenSessionByAuthorization("auth-1"); ok {
		t.Fatal("ended session still open")
	}
	ended, ok := store.GetSession(session.ID)
	if !ok || ended.Status != "ended" || ended.EndReason != "logout" {
		t.Fatalf("ended session mismatch: %+v %v", ended, ok)
	}
}

func TestActivityStoreInterruptOnLoad(t *testing.T) {
	dir := t.TempDir()
	store := openTestActivityStore(t, dir)
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	session := ActivitySession{
		ID: NewActivityID("activity-session"), Origin: "https://app.example",
		StartedAt: time.Now().UnixMilli(), Status: "connected",
	}
	if err := store.CreateSession(session); err != nil {
		t.Fatal(err)
	}
	_ = store.shared.Close()

	reopened := openTestActivityStore(t, dir)
	if err := reopened.Load(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	got, ok := reopened.GetSession(session.ID)
	if !ok || got.Status != "interrupted" || got.EndedAt == 0 {
		t.Fatalf("interrupted session mismatch: %+v %v", got, ok)
	}
}

func TestRejectOrphanOperationsTable(t *testing.T) {
	store := openTestActivityStore(t, t.TempDir())
	if _, err := store.shared.Writer.Exec("CREATE TABLE connect_activity_operations(id TEXT)"); err != nil {
		t.Fatal(err)
	}
	if err := store.Load(); err == nil || !strings.Contains(err.Error(), "unregistered") {
		t.Fatalf("expected unregistered table refusal, got %v", err)
	}
}
