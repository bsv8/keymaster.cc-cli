package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/keymaster.cc-cli/internal/connect"
	"github.com/bsv8/keymaster.cc-cli/internal/mapv1"
	"github.com/bsv8/keymaster.cc-cli/internal/settingsdefaults"
	"github.com/bsv8/keymaster.cc-cli/internal/wallet"
	"github.com/bsv8/keymaster.cc-cli/internal/woc"
)

// paymentRetryInterval 为待重试付款写入的重试间隔。只在队列非空时有定时器，
// 队列清空即停，不常驻 goroutine。
const paymentRetryInterval = 5 * time.Second

// paymentRetryOp 为一次待重试的付款记录写入：put 按快照条件写 next，
// delete 按快照条件删除占位。重试只写记录，绝不重新选币/签名/广播。
type paymentRetryOp struct {
	op   string // "put" | "delete"
	base connect.PaymentRecord
	next connect.PaymentRecord // op=="put" 时的目标记录
}

// enqueuePaymentWrite 将落盘失败的付款写入排队后台重试，并确保重试定时器已 armed。
// 调用方已因存储失败返回内部错误；App 重试同 ID 会读到旧记录，重试循环负责收敛。
// 已关闭（永久停止标记）则丢弃，不再接受新的重试，避免关闭后旧实例继续写盘。
func (d *Daemon) enqueuePaymentWrite(key string, op paymentRetryOp) {
	d.paymentRetryMu.Lock()
	defer d.paymentRetryMu.Unlock()
	if d.paymentRetryStopped {
		return
	}
	if d.paymentRetry == nil {
		d.paymentRetry = map[string]paymentRetryOp{}
	}
	d.paymentRetry[key] = op
	if d.paymentRetryTimer == nil {
		d.paymentRetryTimer = time.AfterFunc(paymentRetryInterval, func() { d.retryPaymentWrites() })
	}
}

// retryPaymentWrites 重试所有待写付款记录。成功或状态已推进（条件不匹配）则丢弃；
// 仍落盘失败则保留并重 armed 定时器。绝不重新广播。
// 已关闭时直接丢弃残留，不再写盘（未落盘的收尾由下次启动收敛接管）。
func (d *Daemon) retryPaymentWrites() {
	d.paymentRetryMu.Lock()
	if d.paymentRetryStopped {
		d.paymentRetry = map[string]paymentRetryOp{}
		d.paymentRetryTimer = nil
		d.paymentRetryMu.Unlock()
		return
	}
	if len(d.paymentRetry) == 0 {
		d.paymentRetryTimer = nil
		d.paymentRetryMu.Unlock()
		return
	}
	ops := d.paymentRetry
	d.paymentRetry = map[string]paymentRetryOp{}
	d.paymentRetryTimer = nil
	d.paymentRetryWg.Add(1)
	d.paymentRetryMu.Unlock()
	defer d.paymentRetryWg.Done()
	for key, op := range ops {
		var ok bool
		var err error
		if op.op == "delete" {
			ok, err = d.connectMgr.Payments().DeleteIfUnchanged(key, op.base)
		} else {
			ok, _, err = d.connectMgr.Payments().PutIfUnchanged(key, op.base, op.next)
		}
		if err != nil {
			// 存储仍不可用：保留重试，不覆盖、不广播。
			// 关闭流程会等待本轮结束；重 armed 由末尾统一按停止标记决定。
			d.paymentRetryMu.Lock()
			if d.paymentRetry == nil {
				d.paymentRetry = map[string]paymentRetryOp{}
			}
			d.paymentRetry[key] = op
			d.paymentRetryMu.Unlock()
			continue
		}
		if !ok {
			// 状态已被推进（终态/收敛/新占位）：丢弃本次重试意图，不覆盖。
			continue
		}
	}
	d.paymentRetryMu.Lock()
	if len(d.paymentRetry) > 0 && d.paymentRetryTimer == nil && !d.paymentRetryStopped {
		d.paymentRetryTimer = time.AfterFunc(paymentRetryInterval, func() { d.retryPaymentWrites() })
	}
	d.paymentRetryMu.Unlock()
}

// stopPaymentRetry 停止付款重试定时器并等待正在执行的重试结束，保证返回后
// 旧实例不再写付款文件；待重试项由下次启动收敛接管，不在关闭时补写。
func (d *Daemon) stopPaymentRetry() {
	d.paymentRetryMu.Lock()
	d.paymentRetryStopped = true
	if d.paymentRetryTimer != nil {
		d.paymentRetryTimer.Stop()
		d.paymentRetryTimer = nil
	}
	d.paymentRetryMu.Unlock()
	d.paymentRetryWg.Wait()
}

// heldPayment 为冻结的付款计划：批准前选币并签名保存，批准后原样广播，不重新选币。
func releaseHeldPayment(h *heldPayment) {
	if h == nil {
		return
	}
	if h.spend != nil {
		_ = h.wallet.Release(h.spend)
	} else if h.prepared != nil {
		_ = h.wallet.ReleasePrepared(h.prepared)
	}
	if h.release != nil {
		h.release()
	}
}

type heldPayment struct {
	prepared *wallet.PreparedUnsigned
	spend    *wallet.SpendResult
	wallet   *wallet.Wallet
	release  func()
}

func (d *Daemon) heldPayments() map[string]*heldPayment {
	d.paymentsMu.Lock()
	defer d.paymentsMu.Unlock()
	if d.paymentHeld == nil {
		d.paymentHeld = map[string]*heldPayment{}
	}
	return d.paymentHeld
}

func (d *Daemon) getHeld(key string) (*heldPayment, bool) {
	d.paymentsMu.Lock()
	defer d.paymentsMu.Unlock()
	h, ok := d.paymentHeld[key]
	return h, ok
}

func (d *Daemon) putHeld(key string, h *heldPayment) {
	d.paymentsMu.Lock()
	defer d.paymentsMu.Unlock()
	if d.paymentHeld == nil {
		d.paymentHeld = map[string]*heldPayment{}
	}
	d.paymentHeld[key] = h
}

func (d *Daemon) deleteHeld(key string) (*heldPayment, bool) {
	d.paymentsMu.Lock()
	defer d.paymentsMu.Unlock()
	h, ok := d.paymentHeld[key]
	if ok {
		delete(d.paymentHeld, key)
	}
	return h, ok
}

// parseMapPublicationRequest 严格校验 MAP v1 协议输出分支；无 protocol 字段时 present=false。
func parseMapPublicationRequest(params map[string]any) (string, mapv1.PublicationData, bool, error) {
	var empty mapv1.PublicationData
	rawID, ok := params["clientRequestId"].(string)
	if !ok || len(rawID) > 128 {
		return "", empty, false, fmt.Errorf("clientRequestId 非法")
	}
	for _, c := range rawID {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == ':' || c == '-') {
			return "", empty, false, fmt.Errorf("clientRequestId 非法")
		}
	}
	arr, ok := params["outputs"].([]any)
	if !ok || len(arr) == 0 {
		return "", empty, false, fmt.Errorf("outputs 必须是非空数组")
	}
	present := false
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			if _, has := m["protocol"]; has {
				present = true
			}
		}
	}
	if !present {
		return rawID, empty, false, nil
	}
	if len(arr) != 1 {
		return "", empty, true, fmt.Errorf("MAP 发布必须且只能包含一个输出")
	}
	m, ok := arr[0].(map[string]any)
	if !ok || len(m) != 4 {
		return "", empty, true, fmt.Errorf("MAP 输出字段非法")
	}
	for k := range m {
		if k != "amount" && k != "protocol" && k != "version" && k != "data" {
			return "", empty, true, fmt.Errorf("MAP 输出含不支持字段")
		}
	}
	amountOK := false
	switch v := m["amount"].(type) {
	case float64:
		amountOK = v == 0
	case int:
		amountOK = v == 0
	case int64:
		amountOK = v == 0
	}
	versionOK := false
	switch v := m["version"].(type) {
	case float64:
		versionOK = v == 1
	case int:
		versionOK = v == 1
	case int64:
		versionOK = v == 1
	}
	if !amountOK || m["protocol"] != "keymaster.map.publication" || !versionOK {
		return "", empty, true, fmt.Errorf("MAP 输出不是受支持的发布协议")
	}
	rawData, ok := m["data"].(map[string]any)
	if !ok {
		return "", empty, true, fmt.Errorf("MAP data 非法")
	}
	data := mapv1.PublicationData{}
	for k, v := range rawData {
		s, isStr := v.(string)
		if !isStr {
			return "", empty, true, fmt.Errorf("MAP data 字段必须是字符串")
		}
		switch k {
		case "type":
			data.Type = s
		case "format":
			data.Format = s
		case "content":
			data.Content = s
		case "father":
			data.Father = s
		default:
			return "", empty, true, fmt.Errorf("MAP data 含不支持字段")
		}
	}
	if err := data.Validate(); err != nil {
		return "", empty, true, err
	}
	return rawID, data, true, nil
}

// parsePaymentRequest 统一解析：MAP 协议分支按当前钱包作者具体化为占位脚本输出。
func parsePaymentRequest(params map[string]any, authorHex string) (string, []connect.PaymentOutput, *mapv1.PublicationData, error) {
	id, data, present, err := parseMapPublicationRequest(params)
	if err != nil {
		return "", nil, nil, err
	}
	if present {
		scriptBytes, err := mapv1.BuildScript(data, authorHex, mapv1.PlaceholderSignature)
		if err != nil {
			return "", nil, nil, err
		}
		return id, []connect.PaymentOutput{{Amount: 0, Script: hex.EncodeToString(scriptBytes)}}, &data, nil
	}
	id2, outputs, err := parsePaymentPayParams(params)
	return id2, outputs, nil, err
}

func validatePaymentRequestParams(params map[string]any) error {
	_, _, present, err := parseMapPublicationRequest(params)
	if err != nil {
		return err
	}
	if present {
		return nil
	}
	_, _, err = parsePaymentPayParams(params)
	return err
}

// parsePaymentPayParams 只做必要结构检查：outputs 非空、金额非负安全整数、script 偶数长度 hex。
// 允许零金额与无法识别的脚本；不做白名单、dust 或脚本执行验收。空脚本允许（零长度锁定脚本）。
func parsePaymentPayParams(params map[string]any) (string, []connect.PaymentOutput, error) {
	rawID, ok := params["clientRequestId"]
	if !ok {
		return "", nil, fmt.Errorf("clientRequestId 必填")
	}
	clientRequestID, ok := rawID.(string)
	if !ok || strings.TrimSpace(clientRequestID) == "" {
		return "", nil, fmt.Errorf("clientRequestId 非法")
	}
	if len(clientRequestID) > 128 {
		return "", nil, fmt.Errorf("clientRequestId 非法")
	}
	for _, c := range clientRequestID {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == ':' || c == '-') {
			return "", nil, fmt.Errorf("clientRequestId 非法")
		}
	}
	rawOutputs, ok := params["outputs"]
	if !ok {
		return "", nil, fmt.Errorf("outputs 必填")
	}
	arr, ok := rawOutputs.([]any)
	if !ok || len(arr) == 0 {
		return "", nil, fmt.Errorf("outputs 必须是非空数组")
	}
	outputs := make([]connect.PaymentOutput, 0, len(arr))
	for i, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			return "", nil, fmt.Errorf("outputs[%d] 非法", i)
		}
		if len(m) != 2 {
			// 只允许 amount/script；多余字段拒绝。
			if _, hasAmount := m["amount"]; !hasAmount {
				return "", nil, fmt.Errorf("outputs[%d].amount 必填", i)
			}
			if _, hasScript := m["script"]; !hasScript {
				return "", nil, fmt.Errorf("outputs[%d].script 必填", i)
			}
			for k := range m {
				if k != "amount" && k != "script" {
					return "", nil, fmt.Errorf("outputs[%d] 含不支持字段", i)
				}
			}
		}
		amountRaw, ok := m["amount"]
		if !ok {
			return "", nil, fmt.Errorf("outputs[%d].amount 必填", i)
		}
		var amount uint64
		switch v := amountRaw.(type) {
		case float64:
			if v != float64(int64(v)) || v < 0 || v > 9007199254740991 {
				return "", nil, fmt.Errorf("outputs[%d].amount 必须是非负安全整数", i)
			}
			amount = uint64(v)
		case int:
			if v < 0 {
				return "", nil, fmt.Errorf("outputs[%d].amount 必须是非负安全整数", i)
			}
			amount = uint64(v)
		case int64:
			if v < 0 || v > 9007199254740991 {
				return "", nil, fmt.Errorf("outputs[%d].amount 必须是非负安全整数", i)
			}
			amount = uint64(v)
		default:
			return "", nil, fmt.Errorf("outputs[%d].amount 必须是非负安全整数", i)
		}
		scriptRaw, ok := m["script"]
		if !ok {
			return "", nil, fmt.Errorf("outputs[%d].script 必填", i)
		}
		scriptHex, ok := scriptRaw.(string)
		if !ok {
			return "", nil, fmt.Errorf("outputs[%d].script 必须是 hex", i)
		}
		if len(scriptHex)%2 != 0 {
			return "", nil, fmt.Errorf("outputs[%d].script 必须是偶数长度 hex", i)
		}
		if len(scriptHex) > 0 {
			for _, c := range scriptHex {
				if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
					return "", nil, fmt.Errorf("outputs[%d].script 必须是 hex", i)
				}
			}
		}
		lowered := strings.ToLower(scriptHex)
		outputs = append(outputs, connect.PaymentOutput{Amount: amount, Script: lowered})
	}
	return clientRequestID, outputs, nil
}

func paymentAssetID(network string) string {
	if network == "main" {
		return "bsv-mainnet"
	}
	return "bsv-testnet"
}

func paymentResultFromRecord(r connect.PaymentRecord) map[string]any {
	out := map[string]any{
		"paymentId":       r.PaymentID,
		"clientRequestId": r.ClientRequestID,
		"status":          string(r.Status),
		"assetId":         paymentAssetID(r.Network),
	}
	if r.Txid != "" && (r.Status == connect.PaymentAccepted || r.Status == connect.PaymentAlreadyKnown) {
		out["txid"] = r.Txid
	}
	if r.Status != connect.PaymentPending {
		// fee/change 仅在冻结后才有；pending 时省略。
		out["feeSatoshis"] = r.FeeSats
		out["changeSatoshis"] = r.ChangeSats
	}
	if r.Reason != "" {
		// 对外只保留稳定原因；cancelled/input-conflict 透出，其他统一为 payment-unresolved。
		if r.Reason == "cancelled" || r.Reason == "input-conflict" {
			out["reason"] = r.Reason
		} else if r.Status == connect.PaymentFailed || r.Status == connect.PaymentUnknown || r.Status == connect.PaymentNotSigned {
			out["reason"] = "payment-unresolved"
		} else {
			out["reason"] = r.Reason
		}
	}
	return out
}

// opConnectPaymentPay 实现 payment.pay：幂等落库 → 冻结输入和保存预览 → 审批 → 提交。
// 首次调用冻结并创建审批返回 approvalId；批准后经 approvalId 认领执行原计划，不重新选币。
func (d *Daemon) opConnectPaymentPay(ctx context.Context, auth connect.Auth, params map[string]any, origin, requestID string) (any, map[string][]byte, *kmapi.ErrorDetail) {
	if !d.isInitialized() {
		return nil, nil, errDetail(kmapi.ErrNotInitialized, "尚未初始化")
	}
	if d.isStopping() {
		return nil, nil, errDetail(kmapi.ErrStopping, "后台停止中")
	}
	d.mu.Lock()
	locked := d.state != StateUnlocked
	d.mu.Unlock()
	if locked {
		return nil, nil, errDetail(kmapi.ErrLocked, "后台已锁定，请先解锁")
	}
	clientRequestID, outputs, mapData, err := parsePaymentRequest(params, auth.WalletPublicKey)
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrBadRequest, err.Error())
	}
	info, settings, err := d.store.Snapshot()
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	network := info.BsvNetwork
	// 占位前复制解锁私钥：为空则直接拒绝，不创建占位，避免留下无冻结的游离 pending。
	d.mu.Lock()
	priv := append([]byte(nil), d.privateKey...)
	d.mu.Unlock()
	if len(priv) == 0 {
		return nil, nil, errDetail(kmapi.ErrLocked, "后台已锁定，请先解锁")
	}
	defer func() {
		for i := range priv {
			priv[i] = 0
		}
	}()
	identityKey := connect.PaymentIdentityKey(network, auth.AppPublicKeyHex, auth.WalletPublicKey)
	key := connect.PaymentRequestKey(identityKey, clientRequestID)
	assetID := paymentAssetID(network)
	var mapPlan *connect.MapPublicationPlan
	outputKind := "script"
	protocolVersion := 0
	if mapData != nil {
		outputKind = "map-publication"
		protocolVersion = 1
		mapPlan = &connect.MapPublicationPlan{Type: mapData.Type, Format: mapData.Format, Content: mapData.Content, Father: mapData.Father, AuthorPublicKeyHex: strings.ToLower(auth.WalletPublicKey)}
	}
	digest := connect.PaymentRequestDigest(identityKey, clientRequestID, outputs, assetID, mapPlan)
	// 原子占住请求 ID：并发相同 ID 只有一者能进入选币/冻结，后到者直接返回已有记录，
	// 不重复创建计划，不覆盖先占者的付款计划。
	activityOperationID, _ := params["activityOperationId"].(string)
	claimedPlaceholder := connect.PaymentRecord{
		Key: key, PaymentID: newPaymentID(), ClientRequestID: clientRequestID,
		Origin: origin, AppPublicKeyHex: auth.AppPublicKeyHex, OwnerPublicKeyHex: auth.WalletPublicKey, Network: network,
		AuthorizationID: auth.AuthorizationID,
		Generation:      d.connectMgr.Generation(),
		RequestDigest:   digest, OutputKind: outputKind, ProtocolVersion: protocolVersion, MapPublication: mapPlan, Outputs: outputs,
		Status: connect.PaymentPending, ActivityOperationID: activityOperationID,
	}
	created, existing, claimErr := d.connectMgr.Payments().Claim(claimedPlaceholder, 64)
	if claimErr != nil {
		if claimErr.Error() == "payment-pending-limit" {
			return nil, nil, errDetail(kmapi.ErrStateConflict, "待处理付款过多")
		}
		return nil, nil, errDetail(kmapi.ErrInternal, claimErr.Error())
	}
	if !created {
		// 已存在：同 ID 换内容报冲突，否则返回原记录（不重复冻结，不新建审批）。
		if existing.RequestDigest != digest {
			return nil, nil, errDetail(kmapi.ErrStateConflict, "clientRequestId 已使用且内容不同")
		}
		return paymentResultFromRecord(existing), nil, nil
	}
	// 本次占位成功，后续冻结/审批/提交都绑定同一 Key 与 RequestDigest。
	paymentID := claimedPlaceholder.PaymentID
	// 冻结：使用钱包选币能力构造完整 outputs + 找零，费用按全部脚本实际长度计算，余额需覆盖总额+矿工费。
	// priv 已在占位前复制并校验非空，此处直接使用占位时快照的授权与网络，不重新读取可变状态。
	wocClient := d.chainClient(network, settings.WOCAPIKey)
	w, releaseWallet, err := wallet.Shared(wocClient, wallet.Options{
		Network: network, PrivateKey: priv,
		FeeRateSatoshisPerKb: settings.FeeRateSatoshisPerKb,
	})
	if err != nil {
		// 共享钱包打开失败：冻结从未开始，条件删除占位以便重试，不留下游离 pending；
		// 删除落盘失败则排队后台重试，调用方仍按内部错误处理。
		if ok, derr := d.connectMgr.Payments().DeleteIfUnchanged(key, claimedPlaceholder); derr != nil {
			d.enqueuePaymentWrite(key, paymentRetryOp{op: "delete", base: claimedPlaceholder})
		} else if !ok {
			// 占位已被推进（理论上仅重启收敛可能）：返回当前记录，不覆盖。
			if curRec, found := d.connectMgr.Payments().Get(key); found {
				return paymentResultFromRecord(curRec), nil, nil
			}
		}
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	// 构造业务输出：顺序即链上顺序，找零由钱包生成。
	// parse 已校验偶数 hex，此处解码理论上不失败；若失败则更新占位为明确未提交，不留游离 pending。
	// 存储失败时返回内部错误，不按成功处理。
	walletOutputs := make([]wallet.Output, 0, len(outputs))
	for _, o := range outputs {
		var scriptBytes []byte
		if o.Script != "" {
			b, herr := hex.DecodeString(o.Script)
			if herr != nil {
				releaseWallet()
				if res, perr := d.failClaimedNotSigned(key, claimedPlaceholder, "script 非法"); perr != nil {
					return nil, nil, perr
				} else {
					return res, nil, nil
				}
			}
			scriptBytes = b
		}
		// 空脚本编码为零长度锁定脚本，不因无法解释而拒绝。
		locking := script.NewFromBytes(scriptBytes)
		if locking == nil {
			releaseWallet()
			if res, perr := d.failClaimedNotSigned(key, claimedPlaceholder, "script 非法"); perr != nil {
				return nil, nil, perr
			} else {
				return res, nil, nil
			}
		}
		walletOutputs = append(walletOutputs, wallet.Output{Satoshis: o.Amount, LockingScript: locking})
	}
	feeRate := settings.FeeRateSatoshisPerKb
	if feeRate <= 0 {
		feeRate = settingsdefaults.FeeRateSatoshisPerKb(network)
	}
	prepared, err := w.PrepareUnsigned(ctx, walletOutputs, feeRate)
	if err != nil {
		releaseWallet()
		msg := err.Error()
		reason := msg
		if strings.Contains(strings.ToLower(msg), "insufficient") || strings.Contains(strings.ToLower(msg), "no-utxos") || strings.Contains(strings.ToLower(msg), "no utxo") {
			reason = "insufficient-balance"
		}
		// 余额不足、构造失败：明确未提交。复用占位记录的同一 PaymentID 与授权快照，不新建记录。
		// 条件更新：占位期间被改写则返回当前记录，不覆盖；存储失败排队后台重试并返回内部错误。
		failRec := claimedPlaceholder
		failRec.Status = connect.PaymentNotSigned
		failRec.Reason = reason
		if ok, _, uerr := d.connectMgr.Payments().PutIfUnchanged(key, claimedPlaceholder, failRec); uerr != nil {
			d.enqueuePaymentWrite(key, paymentRetryOp{op: "put", base: claimedPlaceholder, next: failRec})
			return nil, nil, errDetail(kmapi.ErrInternal, uerr.Error())
		} else if !ok {
			if curRec, found := d.connectMgr.Payments().Get(key); found {
				out := paymentResultFromRecord(curRec)
				if curRec.Reason != "cancelled" && curRec.Reason != "input-conflict" {
					out["reason"] = "payment-unresolved"
				}
				return out, nil, nil
			}
			return nil, nil, errDetail(kmapi.ErrInternal, "付款状态更新失败")
		}
		out := paymentResultFromRecord(failRec)
		// 对外原因收敛为稳定码，本地保留诊断。
		if reason != "cancelled" && reason != "input-conflict" {
			out["reason"] = "payment-unresolved"
		}
		return out, nil, nil
	}
	// 冻结成功：保存预览（原计划）。复用占位记录的同一 PaymentID，只补充冻结值，
	// 不替换 Key/Digest/授权快照；条件更新防止旧快照覆盖后续状态。
	frozenRec := claimedPlaceholder
	frozenRec.Status = connect.PaymentPending
	frozenRec.Txid = ""
	frozenRec.FeeSats = prepared.Fee
	frozenRec.ChangeSats = prepared.Change
	frozenRec.RawHex = prepared.Transaction.Hex()
	{
		var activityTotal uint64 = prepared.Fee
		for _, o := range outputs {
			activityTotal += o.Amount
		}
		frozenRec.ActivityTotalSats = fmt.Sprintf("%d", activityTotal)
	}
	if mapPlan != nil {
		tmpl, terr := mapv1.BuildTemplate(mapv1.TemplateFromTransaction(prepared.Transaction, nil))
		if terr != nil {
			_ = w.ReleasePrepared(prepared)
			releaseWallet()
			if res, perr := d.failClaimedNotSigned(key, claimedPlaceholder, "MAP 模板构造失败"); perr != nil {
				return nil, nil, perr
			} else {
				return res, nil, nil
			}
		}
		mapDigest, derr := mapv1.Digest(tmpl, network)
		if derr != nil {
			_ = w.ReleasePrepared(prepared)
			releaseWallet()
			if res, perr := d.failClaimedNotSigned(key, claimedPlaceholder, "MAP 模板摘要失败"); perr != nil {
				return nil, nil, perr
			} else {
				return res, nil, nil
			}
		}
		frozenRec.TemplateDigest = hex.EncodeToString(mapDigest[:])
	} else {
		unsignedRaw, _ := hex.DecodeString(prepared.Transaction.Hex())
		sum := sha256.Sum256(unsignedRaw)
		frozenRec.TemplateDigest = hex.EncodeToString(sum[:])
	}
	if ok, cur, err := d.connectMgr.Payments().PutIfUnchanged(key, claimedPlaceholder, frozenRec); err != nil {
		_ = w.ReleasePrepared(prepared)
		releaseWallet()
		// 冻结更新落盘失败：条件删除占位以便重试（防误删后续状态），删不动则排队后台重试。
		if ok, derr := d.connectMgr.Payments().DeleteIfUnchanged(key, claimedPlaceholder); derr != nil {
			d.enqueuePaymentWrite(key, paymentRetryOp{op: "delete", base: claimedPlaceholder})
		} else if !ok {
			if curRec, found := d.connectMgr.Payments().Get(key); found {
				return paymentResultFromRecord(curRec), nil, nil
			}
		}
		_ = cur
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	} else if !ok {
		_ = w.ReleasePrepared(prepared)
		releaseWallet()
		// 占位期间记录被改写（终态或收敛）：返回当前记录，不覆盖。
		return paymentResultFromRecord(cur), nil, nil
	}
	d.putHeld(key, &heldPayment{prepared: prepared, wallet: w, release: releaseWallet})
	// 先创建暂存审批（不可见、不可决定），持久化绑定成功后再发布可见。
	// 审批 params 绑定 paymentKey、requestDigest 与冻结值，执行时复核一致，
	// 计划被替换则拒绝，要求重新确认。
	staged := d.connectMgr.Queue().CreateStagedFull(
		auth.AuthorizationID, requestID,
		"payment.pay",
		map[string]any{"clientRequestId": clientRequestID, "paymentKey": key, "requestDigest": digest, "outputs": outputsToMaps(outputs), "feeSatoshis": prepared.Fee, "changeSatoshis": prepared.Change, "templateDigest": frozenRec.TemplateDigest, "mapPublication": mapPlan},
		origin, nil, auth.AppPublicKeyHex, auth.DeploymentID,
	)
	// 回写 ApprovalID，使重启收敛可区分“审批从未创建”与“审批可能已执行”。
	// 条件更新：期间记录被改写则放弃本次审批，禁止旧快照覆盖后续状态。
	// 存储失败则排队删除重试（条件删除，防误删后续状态），调用方返回内部错误。
	approvedRec := frozenRec
	approvedRec.ApprovalID = staged.ID
	if ok, cur, err := d.connectMgr.Payments().PutIfUnchanged(key, frozenRec, approvedRec); err != nil {
		d.connectMgr.Queue().Discard(staged.ID)
		_ = w.ReleasePrepared(prepared)
		if held, has := d.deleteHeld(key); has && held != nil {
			held.release()
		}
		// 绑定回写落盘失败：条件删除占位以便重试（防误删后续状态），
		// 删不动则排队后台重试；调用方返回内部错误，绝不在绑定未落盘时发布审批。
		if ok, derr := d.connectMgr.Payments().DeleteIfUnchanged(key, frozenRec); derr != nil {
			d.enqueuePaymentWrite(key, paymentRetryOp{op: "delete", base: frozenRec})
		} else if !ok {
			_ = cur
		}
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	} else if !ok {
		d.connectMgr.Queue().Discard(staged.ID)
		_ = w.ReleasePrepared(prepared)
		if held, has := d.deleteHeld(key); has && held != nil {
			held.release()
		}
		// 记录已被并发推进：返回当前记录，不覆盖。
		_ = cur
		if curRec, found := d.connectMgr.Payments().Get(key); found {
			return paymentResultFromRecord(curRec), nil, nil
		}
		return nil, nil, errDetail(kmapi.ErrInternal, "付款计划已变化，需重新确认")
	}
	// 绑定已落盘，再让审批可见。Publish 仅内存操作，失败属于逻辑错误，按内部错误处理；
	// 记录按条件删除（防误删后续状态），删不动则排队后台重试。
	if _, published := d.connectMgr.Queue().Publish(staged.ID); !published {
		d.connectMgr.Queue().Discard(staged.ID)
		_ = w.ReleasePrepared(prepared)
		if held, has := d.deleteHeld(key); has && held != nil {
			held.release()
		}
		if ok, derr := d.connectMgr.Payments().DeleteIfUnchanged(key, approvedRec); derr != nil {
			d.enqueuePaymentWrite(key, paymentRetryOp{op: "delete", base: approvedRec})
		} else if !ok {
			if curRec, found := d.connectMgr.Payments().Get(key); found {
				return paymentResultFromRecord(curRec), nil, nil
			}
		}
		return nil, nil, errDetail(kmapi.ErrInternal, "审批发布失败")
	}
	return map[string]any{"approvalId": staged.ID, "status": "pending", "paymentId": paymentID}, nil, nil
}

func outputsToMaps(outputs []connect.PaymentOutput) []any {
	out := make([]any, 0, len(outputs))
	for _, o := range outputs {
		out = append(out, map[string]any{"amount": o.Amount, "script": o.Script})
	}
	return out
}

// failClaimedNotSigned 将占位记录条件收敛为未提交（复用同一 PaymentID 与授权快照），
// 并返回对外展示结果。占位期间被改写则返回当前记录，不覆盖。
// 存储失败时排队后台重试并返回内部错误，调用方不得按成功处理。
func (d *Daemon) failClaimedNotSigned(key string, base connect.PaymentRecord, reason string) (map[string]any, *kmapi.ErrorDetail) {
	failRec := base
	failRec.Status = connect.PaymentNotSigned
	failRec.Reason = reason
	if ok, _, err := d.connectMgr.Payments().PutIfUnchanged(key, base, failRec); err != nil {
		d.enqueuePaymentWrite(key, paymentRetryOp{op: "put", base: base, next: failRec})
		return nil, errDetail(kmapi.ErrInternal, err.Error())
	} else if !ok {
		if curRec, found := d.connectMgr.Payments().Get(key); found {
			out := paymentResultFromRecord(curRec)
			if curRec.Reason != "cancelled" && curRec.Reason != "input-conflict" {
				out["reason"] = "payment-unresolved"
			}
			return out, nil
		}
		return nil, errDetail(kmapi.ErrInternal, "付款状态更新失败")
	}
	out := paymentResultFromRecord(failRec)
	out["reason"] = "payment-unresolved"
	return out, nil
}

func newPaymentID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "pay_" + hex.EncodeToString(b)
}

// signPreparedPayment 按持久化计划签名：MAP 计划先附签并验签，再签交易输入。
func (d *Daemon) signPreparedPayment(rec connect.PaymentRecord, held *heldPayment) (*wallet.SpendResult, error) {
	if held == nil || held.prepared == nil || held.wallet == nil {
		return nil, fmt.Errorf("付款计划不可用")
	}
	if rec.OutputKind != "map-publication" {
		return held.wallet.SignPrepared(held.prepared, nil)
	}
	plan := rec.MapPublication
	if plan == nil || rec.ProtocolVersion != 1 {
		return nil, fmt.Errorf("MAP 计划缺失")
	}
	if !strings.EqualFold(plan.AuthorPublicKeyHex, rec.OwnerPublicKeyHex) {
		return nil, fmt.Errorf("MAP 作者与付款归属不一致")
	}
	data := mapv1.PublicationData{Type: plan.Type, Format: plan.Format, Content: plan.Content, Father: plan.Father}
	placeholder, err := mapv1.BuildScript(data, plan.AuthorPublicKeyHex, mapv1.PlaceholderSignature)
	if err != nil {
		return nil, err
	}
	if len(rec.Outputs) != 1 || !strings.EqualFold(rec.Outputs[0].Script, hex.EncodeToString(placeholder)) {
		return nil, fmt.Errorf("MAP 付款计划已变化")
	}
	templateTx := mapv1.TemplateFromTransaction(held.prepared.Transaction, nil)
	templateBytes, err := mapv1.BuildTemplate(templateTx)
	if err != nil {
		return nil, err
	}
	digest, err := mapv1.Digest(templateBytes, rec.Network)
	if err != nil {
		return nil, err
	}
	if rec.TemplateDigest != "" && !strings.EqualFold(rec.TemplateDigest, hex.EncodeToString(digest[:])) {
		return nil, fmt.Errorf("MAP 模板已变化")
	}
	d.mu.Lock()
	priv := append([]byte(nil), d.privateKey...)
	d.mu.Unlock()
	defer func() {
		for i := range priv {
			priv[i] = 0
		}
	}()
	if len(priv) == 0 {
		return nil, fmt.Errorf("钱包已锁定")
	}
	signatureHex, err := mapv1.SignDigest(priv, digest)
	if err != nil {
		return nil, err
	}
	signedScript, err := mapv1.BuildScript(data, plan.AuthorPublicKeyHex, signatureHex)
	if err != nil {
		return nil, err
	}
	signedTemplateTx := templateTx
	signedTemplateTx.Outputs = append([]mapv1.TemplateOutput(nil), templateTx.Outputs...)
	signedTemplateTx.Outputs[0].Script = signedScript
	if !mapv1.Verify(signedTemplateTx, rec.Network) {
		return nil, fmt.Errorf("MAP 签名验证失败")
	}
	spend, err := held.wallet.SignPrepared(held.prepared, func(tx *transaction.Transaction) error {
		if len(tx.Outputs) == 0 {
			return fmt.Errorf("MAP 输出缺失")
		}
		tx.Outputs[0].LockingScript = script.NewFromBytes(signedScript)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := verifyFinalMapPayment(spend, signedTemplateTx, rec.Network); err != nil {
		return nil, err
	}
	return spend, nil
}

// 核对即将落盘和广播的原文。模板比较忽略输入解锁脚本，保留完整的附签输出和找零。
func verifyFinalMapPayment(spend *wallet.SpendResult, expected mapv1.TemplateTx, network string) error {
	tx, err := transaction.NewTransactionFromHex(spend.RawHex)
	if err != nil {
		return err
	}
	actual := mapv1.TemplateFromTransaction(tx, nil)
	want, err := mapv1.BuildTemplate(expected)
	if err != nil {
		return err
	}
	got, err := mapv1.BuildTemplate(actual)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, want) || !mapv1.Verify(actual, network) {
		return errors.New("最终 MAP 交易与批准的计划不一致")
	}
	var balance uint64
	for _, input := range spend.Inputs {
		balance += input.Value
	}
	for _, out := range actual.Outputs {
		if out.Amount > balance {
			return errors.New("MAP 输出超过输入")
		}
		balance -= out.Amount
	}
	if balance != spend.Fee {
		return errors.New("最终 MAP 交易矿工费不一致")
	}
	return nil
}

// execPaymentApproved 执行已批准的付款：复核原授权及运行代际后，对原计划广播，不重新选币。
// 审批绑定不可替换的付款记录与计划摘要：核对 paymentKey、requestDigest 与冻结值，
// 计划被替换则拒绝，要求重新确认。
func (d *Daemon) execPaymentApproved(ctx context.Context, approval connect.Approval) (any, map[string][]byte, *kmapi.ErrorDetail) {
	params := approval.Params
	keyRaw, _ := params["paymentKey"].(string)
	if keyRaw == "" {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "审批缺少付款引用")
	}
	rec, ok := d.connectMgr.Payments().Get(keyRaw)
	if !ok {
		return nil, nil, errDetail(kmapi.ErrNotFound, "付款不存在")
	}
	// 复核原授权与运行代际，并核对审批与付款记录的绑定。不借新授权继续旧申请。
	// 广播前确定无法继续（授权失效、绑定破裂）时，持久收敛为未提交并释放冻结，
	// 再返回错误；未知结果的责任继续保留。
	auth, perr := d.validatePaymentAuth(rec, approval)
	if perr != nil {
		d.convergePaymentNotSigned(rec, "auth-invalid")
		return nil, nil, perr
	}
	_ = auth
	// 运行代际已在 validatePaymentAuth 中校验。
	if rec.Status == connect.PaymentAccepted || rec.Status == connect.PaymentAlreadyKnown || rec.Status == connect.PaymentFailed || rec.Status == connect.PaymentNotSigned {
		return paymentResultFromRecord(rec), nil, nil
	}
	// 审批必须绑定创建时的冻结计划；缺绑定字段的旧审批直接拒绝，需重新确认。
	// 绑定破裂属于 plan 侧确定失败，同样收敛为未提交并释放冻结（见上）。
	if !checkApprovalPlanBinding(approval, rec) {
		d.convergePaymentNotSigned(rec, "plan-changed")
		return nil, nil, errDetail(kmapi.ErrStateConflict, "付款计划已变化，需重新确认")
	}
	// 持久记录必须已载有 ApprovalID 才允许广播（创建时先落盘绑定再发布审批）。
	// 缺失说明绑定回写失败：禁止广播，收敛为未提交并释放冻结，不留“可能提交”悬置。
	if rec.ApprovalID == "" {
		d.convergePaymentNotSigned(rec, "binding-missing")
		return nil, nil, errDetail(kmapi.ErrInternal, "付款审批绑定缺失，需重新确认")
	}
	if rec.ApprovalID != approval.ID {
		return nil, nil, errDetail(kmapi.ErrStateConflict, "付款计划已变化，需重新确认")
	}
	var rawHex, txid string
	held, hasHeld := d.getHeld(keyRaw)
	if !hasHeld || held == nil || held.prepared == nil {
		d.convergePaymentNotSigned(rec, "held-missing")
		return nil, nil, errDetail(kmapi.ErrInternal, "付款计划不可用，需重新确认")
	}
	if held.prepared.Transaction.Hex() != rec.RawHex {
		return nil, nil, errDetail(kmapi.ErrStateConflict, "付款计划已变化，需重新确认")
	}
	// 广播前提交点复核：授权在执行入口校验后被撤销则收敛为未提交并释放冻结，
	// 绝不在撤销后广播。此处不再重新选币，签名仅在复核通过后发生。
	if _, rerr := d.recheckAuthLive(rec.AuthorizationID); rerr != nil {
		d.convergePaymentNotSigned(rec, "auth-invalid")
		return nil, nil, rerr
	}
	signedSpend, serr := d.signPreparedPayment(rec, held)
	if serr != nil {
		d.convergePaymentNotSigned(rec, "sign-failed")
		return nil, nil, errDetail(kmapi.ErrInternal, serr.Error())
	}
	held.spend = signedSpend
	held.prepared = nil
	// 先持久化已签原文再广播；落盘失败不广播。
	signedRec := rec
	signedRec.RawHex = signedSpend.RawHex
	signedRec.Txid = signedSpend.TxID
	if ok, _, err := d.connectMgr.Payments().PutIfUnchanged(keyRaw, rec, signedRec); err != nil {
		d.enqueuePaymentWrite(keyRaw, paymentRetryOp{op: "put", base: rec, next: signedRec})
		d.convergePaymentNotSigned(rec, "sign-persist-failed")
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	} else if !ok {
		d.convergePaymentNotSigned(rec, "plan-changed")
		return nil, nil, errDetail(kmapi.ErrStateConflict, "付款计划已变化，需重新确认")
	}
	rec = signedRec
	rawHex = signedSpend.RawHex
	txid = signedSpend.TxID
	_ = rawHex
	_ = txid
	var broadcastErr error
	var broadcastTxid string
	broadcastTxid, broadcastErr = held.wallet.BroadcastPrepared(ctx, "connect-payment", held.spend)
	held.release()
	d.deleteHeld(keyRaw)
	if broadcastErr != nil {
		status, reason := classifyBroadcastErr(broadcastErr)
		updated := rec
		updated.Status = status
		updated.Reason = reason
		// 条件更新：期间被并发推进则返回当前记录，不覆盖；
		// 存储失败则排队后台重试，并返回已取得的广播结果（不得把旧 pending 当作执行结果缓存）。
		if ok, _, err := d.connectMgr.Payments().PutIfUnchanged(keyRaw, rec, updated); err != nil {
			d.enqueuePaymentWrite(keyRaw, paymentRetryOp{op: "put", base: rec, next: updated})
			return paymentResultFromRecord(updated), nil, nil
		} else if !ok {
			if curRec, found := d.connectMgr.Payments().Get(keyRaw); found {
				return paymentResultFromRecord(curRec), nil, nil
			}
			return nil, nil, errDetail(kmapi.ErrInternal, "付款状态更新失败")
		}
		rec = updated
		return paymentResultFromRecord(rec), nil, nil
	}
	// 广播接受或同笔交易已知：成功，返回 txid。
	_ = broadcastTxid
	updated := rec
	updated.Status = connect.PaymentAccepted
	if broadcastTxid != "" {
		updated.Txid = normalizeTxid(broadcastTxid)
	} else if updated.Txid == "" {
		updated.Txid = txid
	}
	updated.Reason = ""
	if ok, _, err := d.connectMgr.Payments().PutIfUnchanged(keyRaw, rec, updated); err != nil {
		// 落盘失败：排队后台重试，返回已取得的广播结果（不得把旧 pending 当作执行结果缓存）。
		d.enqueuePaymentWrite(keyRaw, paymentRetryOp{op: "put", base: rec, next: updated})
		return paymentResultFromRecord(updated), nil, nil
	} else if !ok {
		if curRec, found := d.connectMgr.Payments().Get(keyRaw); found {
			return paymentResultFromRecord(curRec), nil, nil
		}
		return nil, nil, errDetail(kmapi.ErrInternal, "付款状态更新失败")
	}
	rec = updated
	return paymentResultFromRecord(rec), nil, nil
}

// convergePaymentNotSigned 将广播前确定无法继续的申请持久收敛为未提交并释放
// 原冻结资源（held 输入与 Shared 引用），再由调用方返回对应错误。
// 仅用于广播尚未发生的确定性失败；广播结果未知时不得调用（责任继续保留）。
// 条件更新：记录已被并发推进则不覆盖，直接返回。仅 pending 可收敛，
// 已终态（accepted/failed/not_signed/unknown）绝不回退。
// 存储失败时记录保持原状（已回滚），但冻结必须释放，否则资金在当前进程
// 持续冻结；调用方仍返回原错误，不静默跳过。
func (d *Daemon) convergePaymentNotSigned(rec connect.PaymentRecord, reason string) {
	if rec.Status != connect.PaymentPending {
		return
	}
	updated := rec
	updated.Status = connect.PaymentNotSigned
	updated.Reason = reason
	ok, _, err := d.connectMgr.Payments().PutIfUnchanged(rec.Key, rec, updated)
	if err != nil {
		// 落盘失败：记录未变（已回滚），排队后台重试收敛；但冻结必须立即释放，
		// 否则资金在当前进程持续冻结。调用方仍返回原错误，不静默跳过。
		d.enqueuePaymentWrite(rec.Key, paymentRetryOp{op: "put", base: rec, next: updated})
		if held, has := d.deleteHeld(rec.Key); has && held != nil {
			releaseHeldPayment(held)
		}
		return
	}
	if !ok {
		return
	}
	if held, has := d.deleteHeld(rec.Key); has && held != nil {
		releaseHeldPayment(held)
	}
}

// validatePaymentAuth 复核原授权及运行代际，不借新授权继续旧申请。
// 必须精确绑定创建时的 authorizationId，并核对来源、网络、钱包与代际；任一变化都拒绝，原申请责任仍保留，需重新登录后用新 ID 申请。
func (d *Daemon) validatePaymentAuth(rec connect.PaymentRecord, approval connect.Approval) (connect.Auth, *kmapi.ErrorDetail) {
	if d.connectMgr == nil {
		return connect.Auth{}, errDetail(kmapi.ErrInternal, "Connect 未就绪")
	}
	if rec.AuthorizationID == "" {
		return connect.Auth{}, errDetail(kmapi.ErrNotFound, "授权不存在或已失效")
	}
	a, ok := d.connectMgr.AuthStore().FindByID(rec.AuthorizationID)
	if !ok {
		return connect.Auth{}, errDetail(kmapi.ErrNotFound, "授权不存在或已失效")
	}
	// 审批必须属于同一授权与来源。
	if approval.Origin != a.Origin {
		return connect.Auth{}, errDetail(kmapi.ErrNotFound, "授权已失效")
	}
	// 付款记录必须属于原授权来源。
	if rec.Origin != a.Origin {
		return connect.Auth{}, errDetail(kmapi.ErrNotFound, "授权已失效")
	}
	if a.Generation == "" || a.Generation != d.connectMgr.Generation() {
		return connect.Auth{}, errDetail(kmapi.ErrNotFound, "授权已过期，请重新登录")
	}
	if a.Generation != rec.Generation {
		return connect.Auth{}, errDetail(kmapi.ErrNotFound, "授权已过期，请重新登录")
	}
	if !d.isInitialized() {
		return connect.Auth{}, errDetail(kmapi.ErrNotInitialized, "尚未初始化")
	}
	info, _, err := d.store.Snapshot()
	if err != nil {
		return connect.Auth{}, errDetail(kmapi.ErrInternal, err.Error())
	}
	d.mu.Lock()
	walletPub := d.publicKey
	d.mu.Unlock()
	if a.Network != info.BsvNetwork || !strings.EqualFold(a.WalletPublicKey, walletPub) {
		return connect.Auth{}, errDetail(kmapi.ErrNotFound, "授权已失效")
	}
	if a.Network != rec.Network || !strings.EqualFold(a.WalletPublicKey, rec.OwnerPublicKeyHex) {
		return connect.Auth{}, errDetail(kmapi.ErrNotFound, "授权已失效")
	}
	// 旧授权不能在广播前补建运行连接；失效按原付款终态规则收尾。
	if d.connectMgr.Connections() == nil || !d.connectMgr.Connections().IsOnline(a.AuthorizationID) {
		return connect.Auth{}, errDetail(kmapi.ErrNotFound, "Connection closed; login again")
	}
	d.connectMgr.Connections().Touch(a.AuthorizationID)
	return a, nil
}

// checkApprovalPlanBinding 核对审批与付款记录的计划绑定：同一 Key、同一请求摘要、
// 同一冻结值（txid/费用/找零）。缺字段的旧审批或任何不一致都拒绝，要求重新确认，
// 不悄悄按新计划执行。
func checkApprovalPlanBinding(approval connect.Approval, rec connect.PaymentRecord) bool {
	params := approval.Params
	if params == nil {
		return false
	}
	if keyRaw, _ := params["paymentKey"].(string); keyRaw == "" || keyRaw != rec.Key {
		return false
	}
	digestRaw, _ := params["requestDigest"].(string)
	if digestRaw == "" || digestRaw != rec.RequestDigest {
		return false
	}
	templateDigestRaw, _ := params["templateDigest"].(string)
	if templateDigestRaw == "" || !strings.EqualFold(templateDigestRaw, rec.TemplateDigest) {
		return false
	}
	feeRaw, ok := params["feeSatoshis"]
	if !ok || !uint64Equal(feeRaw, rec.FeeSats) {
		return false
	}
	changeRaw, ok := params["changeSatoshis"]
	if !ok || !uint64Equal(changeRaw, rec.ChangeSats) {
		return false
	}
	return true
}

func uint64Equal(v any, want uint64) bool {
	switch n := v.(type) {
	case uint64:
		return n == want
	case uint32:
		return uint64(n) == want
	case int:
		return n >= 0 && uint64(n) == want
	case int64:
		return n >= 0 && uint64(n) == want
	case float64:
		return n == float64(int64(n)) && n >= 0 && uint64(n) == want
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i >= 0 && uint64(i) == want
		}
		return false
	default:
		return false
	}
}

// classifyBroadcastErr 统一映射广播结果，优先读取结构化回执，兼容 errors.Join 包装：
//   - Receipt.Status == "failed"：明确拒绝 → failed；
//   - 无错误（accepted/already-known）：调用方已直接成功，不进入此函数；
//   - 其他（含 unknown 回执、超时/断连、钱包内部错误）：未知，不自动重付。
func classifyBroadcastErr(err error) (connect.PaymentStatus, string) {
	var be *woc.BroadcastError
	if errors.As(err, &be) {
		switch be.Receipt.Status {
		case "failed":
			return connect.PaymentFailed, truncateReason(err.Error())
		case "already-known":
			return connect.PaymentAccepted, ""
		case "accepted":
			return connect.PaymentAccepted, ""
		default:
			return connect.PaymentUnknown, truncateReason(err.Error())
		}
	}
	return connect.PaymentUnknown, truncateReason(err.Error())
}

func truncateReason(s string) string {
	if len(s) > 256 {
		return s[:256]
	}
	return s
}

func normalizeTxid(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// opConnectPaymentStatus 实现 payment.status：只读查询，不自动重付。
func (d *Daemon) opConnectPaymentStatus(ctx context.Context, auth connect.Auth, params map[string]any, origin string) (any, *kmapi.ErrorDetail) {
	rawID, ok := params["clientRequestId"]
	if !ok {
		return nil, errDetail(kmapi.ErrBadRequest, "clientRequestId 必填")
	}
	clientRequestID, ok := rawID.(string)
	if !ok || strings.TrimSpace(clientRequestID) == "" {
		return nil, errDetail(kmapi.ErrBadRequest, "clientRequestId 非法")
	}
	info, _, err := d.store.Snapshot()
	if err != nil {
		return nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	network := info.BsvNetwork
	identityKey := connect.PaymentIdentityKey(network, auth.AppPublicKeyHex, auth.WalletPublicKey)
	key := connect.PaymentRequestKey(identityKey, clientRequestID)
	rec, ok := d.connectMgr.Payments().Get(key)
	if !ok {
		return nil, errDetail(kmapi.ErrNotFound, "付款不存在")
	}
	// 身份隔离：记录必须属于当前授权身份，否则视为不存在。
	if rec.AppPublicKeyHex != auth.AppPublicKeyHex || !strings.EqualFold(rec.OwnerPublicKeyHex, auth.WalletPublicKey) || rec.Network != network {
		return nil, errDetail(kmapi.ErrNotFound, "付款不存在")
	}
	return paymentResultFromRecord(rec), nil
}

// rejectPaymentByApproval 在审批被拒绝/取消时将付款置为未提交，避免悬挂 pending。
// 条件更新：仅 pending 可收敛，已终态（并发执行完成等）则不覆盖。存储失败时
// 记录保持原状（已回滚）并排队后台重试，但冻结必须释放——该审批已终态，
// 不会再有执行来广播，不静默跳过。
func (d *Daemon) rejectPaymentByApproval(approval connect.Approval, reason string) {
	params := approval.Params
	if params == nil {
		return
	}
	keyRaw, _ := params["paymentKey"].(string)
	if keyRaw == "" {
		return
	}
	rec, ok := d.connectMgr.Payments().Get(keyRaw)
	if !ok {
		return
	}
	if rec.Status != connect.PaymentPending {
		return
	}
	updated := rec
	updated.Status = connect.PaymentNotSigned
	updated.Reason = reason
	if ok, _, err := d.connectMgr.Payments().PutIfUnchanged(keyRaw, rec, updated); err != nil {
		d.enqueuePaymentWrite(keyRaw, paymentRetryOp{op: "put", base: rec, next: updated})
		if held, has := d.deleteHeld(keyRaw); has && held != nil {
			releaseHeldPayment(held)
		}
		return
	} else if !ok {
		return
	}
	if held, has := d.deleteHeld(keyRaw); has && held != nil {
		// 释放冻结输入，不广播。
		releaseHeldPayment(held)
	}
}

var _ = json.Marshal
var _ = fmt.Sprintf
