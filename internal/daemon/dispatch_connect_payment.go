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
	"github.com/bsv8/keymaster.cc-cli/internal/appconfig"
	"github.com/bsv8/keymaster.cc-cli/internal/connect"
	"github.com/bsv8/keymaster.cc-cli/internal/mapv1"
	"github.com/bsv8/keymaster.cc-cli/internal/servicecatalog"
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

// 释放确定未提交的付款计划和钱包引用。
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

// releaseFrozenPaymentsForAppDelete 完整删除 App 前释放其待审批付款的冻结输入：
// 先取消未执行审批，再对仍为 pending 且未进入执行（无已认领审批、无已签名
// spend）的付款记录释放冻结。释放失败返回错误且保留 held 与付款记录，
// 调用方必须据此中止删除并保留主行；成功后冻结输入立即可再用。
// 仅内存中存在（本进程冻结）的计划可释放；重启后 held 已不存在，
// 钱包内存池亦随进程重置，无需处理。
func (d *Daemon) releaseFrozenPaymentsForAppDelete(network, ownerPub, appPub string) error {
	if d.connectMgr == nil {
		return nil
	}
	// 先取消未执行审批。已认领的执行实例已取走自己的冻结计划。
	_ = d.connectMgr.Queue().CancelByApp(appPub)
	var errs []error
	for _, rec := range d.connectMgr.Payments().List() {
		if rec.Network != network || !strings.EqualFold(rec.OwnerPublicKeyHex, ownerPub) ||
			!strings.EqualFold(rec.AppPublicKeyHex, appPub) || rec.Status != connect.PaymentPending {
			continue
		}
		if rec.PaymentID == "" {
			continue
		}
		if rec.ApprovalID != "" {
			if ap, ok := d.connectMgr.Queue().Get(rec.ApprovalID); ok && ap.Status == "approved" {
				// 已批准待执行/执行中：禁止释放，沿系统资金处理规则收尾。
				continue
			}
		}
		held, ok := d.deleteHeld(rec.PaymentID)
		if !ok || held == nil {
			continue
		}
		if held.spend != nil {
			// 已签名支出计划不属于可直接释放的未签名冻结。
			d.putHeld(rec.PaymentID, held)
			continue
		}
		if held.prepared != nil {
			if err := held.wallet.ReleasePrepared(held.prepared); err != nil {
				d.putHeld(rec.PaymentID, held)
				errs = append(errs, fmt.Errorf("release frozen payment %s: %w", rec.PaymentID, err))
				continue
			}
		}
		if held.release != nil {
			held.release()
		}
	}
	return errors.Join(errs...)
}

// validatePaymentRequestParams 结构校验类型化付款参数（审批入队阶段）。
// 身份绑定与验签在执行前构造阶段完成（parseTypedPayment），结论一致。
func validatePaymentRequestParams(params map[string]any) error {
	return validateTypedPaymentParams(params)
}

// 摘要只覆盖规范化的请求字段，不依赖当前报价有效期或发布者配置。
func typedRequestDigest(identity, id string, outputs []typedOutput) (string, error) {
	raw, err := json.Marshal([]any{"keymaster.connect-payment-request.v1", identity, id, outputs})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (d *Daemon) existingPaymentResult(existing connect.PaymentRecord, digest string) (map[string]any, *kmapi.ErrorDetail) {
	if existing.RequestDigest != digest {
		return nil, errDetail(kmapi.ErrStateConflict, "clientRequestId 已使用且内容不同")
	}
	return d.paymentResultFromRecord(existing), nil
}

// trustedPublisherPublicKey 按可信 origin 在钱包认可的域名服务配置内解析发布者公钥。
// origin 只用于选择配置条目，可信度来自配置内携带的公钥本身；绝不取 App 请求携带值。
// 第三方同 origin 多个不同公钥视为不可信返回空。
func trustedPublisherPublicKey(network, origin string, servers []appconfig.DomainServer) string {
	// 同源自定义配置不能覆盖或抵消官方信任。开发地址覆盖不继承官方公钥。
	official := servicecatalog.Builtin(network).Domain
	if builtinOrigin, err := servicecatalog.BaseURL(network, "domain"); err == nil && builtinOrigin == official.BaseURL && origin == builtinOrigin {
		return official.PublisherPublicKeyHex
	}
	found := ""
	for _, server := range servers {
		if server.PublisherPublicKeyHex == "" || !appconfig.ValidCompressedPublicKeyHex(server.PublisherPublicKeyHex) {
			continue
		}
		if server.Network != "" && server.Network != network {
			continue
		}
		serverOrigin, err := appconfig.DomainServiceOrigin(server.BaseURL)
		if err != nil || serverOrigin != origin {
			continue
		}
		key := strings.ToLower(server.PublisherPublicKeyHex)
		if found != "" && found != key {
			return ""
		}
		found = key
	}
	return found
}

func paymentAssetID(network string) string {
	if network == "main" {
		return "bsv-mainnet"
	}
	return "bsv-testnet"
}

func (d *Daemon) paymentResultFromRecord(r connect.PaymentRecord) map[string]any {
	out := map[string]any{
		"paymentId":       r.PaymentID,
		"clientRequestId": r.ClientRequestID,
		"status":          string(r.Status),
		"assetId":         paymentAssetID(r.Network),
	}
	// 展示名按当前 App 表解析；查不到（已删除）时省略，由展示层回落公钥。
	if d != nil && d.connectMgr != nil && r.AppPublicKeyHex != "" {
		if row, ok := d.connectMgr.LaunchHistory().Get(r.Network, r.OwnerPublicKeyHex, r.AppPublicKeyHex); ok {
			if name := launchDisplayName(row); name != "" {
				out["appName"] = name
			}
		}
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
	info, settings, err := d.store.Snapshot()
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	network := info.BsvNetwork
	clientRequestID, typed, err := parseTypedOutputs(params)
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrBadRequest, err.Error())
	}
	identityKey := connect.PaymentIdentityKey(network, auth.AppPublicKeyHex, auth.WalletPublicKey)
	key := connect.PaymentRequestKey(identityKey, clientRequestID)
	digest, err := typedRequestDigest(identityKey, clientRequestID, typed)
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	// 原单只读返回。并发首次请求仍由下方原子 Claim 仲裁。
	if existing, found := d.connectMgr.Payments().Get(key); found {
		result, failure := d.existingPaymentResult(existing, digest)
		return result, nil, failure
	}
	isQuote := len(typed) == 2 && typed[1].Protocol == protocolQuote
	trustedPublisherHex := ""
	wocClient := d.chainClient(network, settings.WOCAPIKey)
	var quoteHeight int64
	quoteHeightKnown := false
	if isQuote {
		trustedPublisherHex = trustedPublisherPublicKey(network, origin, settings.DomainServers)
		// 报价有效期以钱包可信链高度判定；不可用时停止本次提交。
		height, herr := wocClient.FreshChainHeight(ctx)
		if herr != nil {
			return nil, nil, errDetail(kmapi.ErrInternal, "链高度不可用，停止提交")
		}
		quoteHeight, quoteHeightKnown = int64(height), true
	}
	parsed, err := buildTypedPayment(clientRequestID, typed, typedPaymentContext{
		Network: network, WalletPublicKeyHex: auth.WalletPublicKey, Origin: origin,
		TrustedPublisherPublicKeyHex: trustedPublisherHex,
		CurrentHeight:                quoteHeight, HeightKnown: quoteHeightKnown,
	})
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrBadRequest, err.Error())
	}
	outputs := parsed.Outputs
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
	mapPlan := parsed.MapPlan
	outputKind := parsed.Kind
	protocolVersion := parsed.ProtocolVersion
	// 原子占住请求 ID：并发相同 ID 只有一者能进入选币/冻结，后到者直接返回已有记录，
	// 不重复创建计划，不覆盖先占者的付款计划。
	activityOperationID, _ := params["activityOperationId"].(string)
	claimedPlaceholder := connect.PaymentRecord{
		Key: key, PaymentID: newPaymentID(), ClientRequestID: clientRequestID,
		Origin: origin, AppPublicKeyHex: auth.AppPublicKeyHex, OwnerPublicKeyHex: auth.WalletPublicKey, Network: network,
		AuthorizationID: auth.AuthorizationID,
		Generation:      d.connectMgr.Generation(),
		RequestDigest:   digest, OutputKind: outputKind, ProtocolVersion: protocolVersion, MapPublication: mapPlan,
		DomainRegistrationQuote: parsed.QuotePlan, DomainOrder: parsed.OrderPlan, Outputs: outputs,
		Status: connect.PaymentPending, ActivityOperationID: activityOperationID,
	}
	d.appDeleteMu.Lock()
	if _, e := d.recheckAuthLive(auth.AuthorizationID); e != nil {
		d.appDeleteMu.Unlock()
		return nil, nil, e
	}
	created, existing, claimErr := d.connectMgr.Payments().Claim(claimedPlaceholder, 64)
	d.appDeleteMu.Unlock()
	if claimErr != nil {
		if claimErr.Error() == "payment-pending-limit" {
			return nil, nil, errDetail(kmapi.ErrStateConflict, "待处理付款过多")
		}
		return nil, nil, errDetail(kmapi.ErrInternal, claimErr.Error())
	}
	if !created {
		// 已存在：同 ID 换内容报冲突，否则返回原记录（不重复冻结，不新建审批）。
		result, failure := d.existingPaymentResult(existing, digest)
		return result, nil, failure
	}
	// 本次占位成功，后续冻结/审批/提交都绑定同一 Key 与 RequestDigest。
	paymentID := claimedPlaceholder.PaymentID
	// 冻结：使用钱包选币能力构造完整 outputs + 找零，费用按全部脚本实际长度计算，余额需覆盖总额+矿工费。
	// priv 已在占位前复制并校验非空，此处直接使用占位时快照的授权与网络，不重新读取可变状态。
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
				return d.paymentResultFromRecord(curRec), nil, nil
			}
		}
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	// 构造业务输出：顺序即链上顺序，找零由钱包生成。
	// 类型化构造已生成具体脚本，此处解码理论上不失败；若失败则更新占位为明确未提交，不留游离 pending。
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
				out := d.paymentResultFromRecord(curRec)
				if curRec.Reason != "cancelled" && curRec.Reason != "input-conflict" {
					out["reason"] = "payment-unresolved"
				}
				return out, nil, nil
			}
			return nil, nil, errDetail(kmapi.ErrInternal, "付款状态更新失败")
		}
		out := d.paymentResultFromRecord(failRec)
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
	// 只串行提交本地冻结与审批，不持锁等待选币、用户或网络。
	d.appDeleteMu.Lock()
	defer d.appDeleteMu.Unlock()
	if ok, cur, err := d.connectMgr.Payments().PutIfUnchanged(key, claimedPlaceholder, frozenRec); err != nil {
		_ = w.ReleasePrepared(prepared)
		releaseWallet()
		// 冻结更新落盘失败：条件删除占位以便重试（防误删后续状态），删不动则排队后台重试。
		if ok, derr := d.connectMgr.Payments().DeleteIfUnchanged(key, claimedPlaceholder); derr != nil {
			d.enqueuePaymentWrite(key, paymentRetryOp{op: "delete", base: claimedPlaceholder})
		} else if !ok {
			if curRec, found := d.connectMgr.Payments().Get(key); found {
				return d.paymentResultFromRecord(curRec), nil, nil
			}
		}
		_ = cur
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	} else if !ok {
		_ = w.ReleasePrepared(prepared)
		releaseWallet()
		// 占位期间记录被改写（终态或收敛）：返回当前记录，不覆盖。
		return d.paymentResultFromRecord(cur), nil, nil
	}
	d.putHeld(frozenRec.PaymentID, &heldPayment{prepared: prepared, wallet: w, release: releaseWallet})
	// 先创建暂存审批（不可见、不可决定），持久化绑定成功后再发布可见。
	// 审批 params 绑定 paymentKey、requestDigest 与冻结值，执行时复核一致，
	// 计划被替换则拒绝，要求重新确认。
	staged := d.connectMgr.Queue().CreateStagedFull(
		auth.AuthorizationID, requestID,
		"payment.pay",
		map[string]any{"clientRequestId": clientRequestID, "paymentKey": key, "requestDigest": digest, "outputs": outputsToMaps(outputs), "feeSatoshis": prepared.Fee, "changeSatoshis": prepared.Change, "templateDigest": frozenRec.TemplateDigest, "mapPublication": mapPlan, "outputKind": outputKind, "interpretation": parsed.Interpretation, "domainRegistrationQuote": parsed.QuotePlan, "domainOrder": parsed.OrderPlan},
		origin, nil, auth.AppPublicKeyHex, auth.SandboxInstanceID,
	)
	// 回写 ApprovalID，使重启收敛可区分“审批从未创建”与“审批可能已执行”。
	// 条件更新：期间记录被改写则放弃本次审批，禁止旧快照覆盖后续状态。
	// 存储失败则排队删除重试（条件删除，防误删后续状态），调用方返回内部错误。
	approvedRec := frozenRec
	approvedRec.ApprovalID = staged.ID
	if ok, cur, err := d.connectMgr.Payments().PutIfUnchanged(key, frozenRec, approvedRec); err != nil {
		d.connectMgr.Queue().Discard(staged.ID)
		_ = w.ReleasePrepared(prepared)
		if held, has := d.deleteHeld(frozenRec.PaymentID); has && held != nil {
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
		if held, has := d.deleteHeld(frozenRec.PaymentID); has && held != nil {
			held.release()
		}
		// 记录已被并发推进：返回当前记录，不覆盖。
		_ = cur
		if curRec, found := d.connectMgr.Payments().Get(key); found {
			return d.paymentResultFromRecord(curRec), nil, nil
		}
		return nil, nil, errDetail(kmapi.ErrInternal, "付款计划已变化，需重新确认")
	}
	// 绑定已落盘，再让审批可见。Publish 仅内存操作，失败属于逻辑错误，按内部错误处理；
	// 记录按条件删除（防误删后续状态），删不动则排队后台重试。
	if _, published := d.connectMgr.Queue().Publish(staged.ID); !published {
		d.connectMgr.Queue().Discard(staged.ID)
		_ = w.ReleasePrepared(prepared)
		if held, has := d.deleteHeld(frozenRec.PaymentID); has && held != nil {
			held.release()
		}
		if ok, derr := d.connectMgr.Payments().DeleteIfUnchanged(key, approvedRec); derr != nil {
			d.enqueuePaymentWrite(key, paymentRetryOp{op: "delete", base: approvedRec})
		} else if !ok {
			if curRec, found := d.connectMgr.Payments().Get(key); found {
				return d.paymentResultFromRecord(curRec), nil, nil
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
			out := d.paymentResultFromRecord(curRec)
			if curRec.Reason != "cancelled" && curRec.Reason != "input-conflict" {
				out["reason"] = "payment-unresolved"
			}
			return out, nil
		}
		return nil, errDetail(kmapi.ErrInternal, "付款状态更新失败")
	}
	out := d.paymentResultFromRecord(failRec)
	out["reason"] = "payment-unresolved"
	return out, nil
}

func newPaymentID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "pay_" + hex.EncodeToString(b)
}

// recheckQuoteAtExecution 提交前复核报价信任事实：链高度有效性与可信发布者配置。
func (d *Daemon) recheckQuoteAtExecution(ctx context.Context, rec connect.PaymentRecord) error {
	if rec.OutputKind != paymentKindQuote {
		return nil
	}
	plan := rec.DomainRegistrationQuote
	if plan == nil {
		return fmt.Errorf("域名报价计划缺失")
	}
	_, settings, err := d.store.Snapshot()
	if err != nil {
		return err
	}
	height, err := d.chainClient(rec.Network, settings.WOCAPIKey).FreshChainHeight(ctx)
	if err != nil {
		return fmt.Errorf("链高度不可用，停止提交: %w", err)
	}
	_, settings, err = d.store.Snapshot()
	if err != nil {
		return err
	}
	return recheckFrozenQuote(rec, typedPaymentContext{Network: rec.Network, WalletPublicKeyHex: rec.OwnerPublicKeyHex,
		TrustedPublisherPublicKeyHex: trustedPublisherPublicKey(rec.Network, rec.Origin, settings.DomainServers), HeightKnown: true, CurrentHeight: int64(height)})
}

func recheckFrozenQuote(rec connect.PaymentRecord, ctx typedPaymentContext) error {
	plan := rec.DomainRegistrationQuote
	if plan == nil || len(rec.Outputs) != 2 || rec.Outputs[1].Amount != 0 {
		return fmt.Errorf("域名报价冻结输出缺失")
	}
	_, err := verifyRegistrationPayment(*plan, typedOutput{Address: plan.PublisherAddress, Amount: rec.Outputs[0].Amount}, ctx)
	if err != nil {
		return err
	}
	if plan.PublisherPublicKeyHex != "" && plan.PublisherPublicKeyHex != ctx.TrustedPublisherPublicKeyHex {
		return fmt.Errorf("发布者信任配置已变化，需重新提交")
	}
	return nil
}

// signPreparedPayment 按持久化计划签名：MAP 计划先附签并验签，再签交易输入。
func (d *Daemon) signPreparedPayment(rec connect.PaymentRecord, held *heldPayment) (*wallet.SpendResult, error) {
	if held == nil || held.prepared == nil || held.wallet == nil {
		return nil, fmt.Errorf("付款计划不可用")
	}
	// 签名前的冻结一致性：由计划字段重建规范脚本并与持久化输出逐字核对，不一致不签名。
	if rec.OutputKind == paymentKindQuote {
		plan := rec.DomainRegistrationQuote
		if plan == nil || len(rec.Outputs) != 2 {
			return nil, fmt.Errorf("域名报价计划缺失")
		}
		if !strings.EqualFold(rec.Outputs[1].Script, quoteScriptHex(*plan)) {
			return nil, fmt.Errorf("域名报价冻结输出与计划不一致")
		}
		recipientScript, err := p2pkhScriptHex(plan.PublisherAddress, rec.Network)
		if err != nil || !strings.EqualFold(rec.Outputs[0].Script, recipientScript) {
			return nil, fmt.Errorf("域名报价收款输出与计划不一致")
		}
	}
	if rec.OutputKind == paymentKindOrder {
		if rec.DomainOrder == nil || len(rec.Outputs) != 2 || !strings.EqualFold(rec.Outputs[1].Script, "006a10"+rec.DomainOrder.OrderID) {
			return nil, fmt.Errorf("域名订单冻结输出与计划不一致")
		}
	}
	if rec.OutputKind != "map-publication" {
		spend, err := held.wallet.SignPrepared(held.prepared, nil)
		if err != nil {
			return nil, err
		}
		if err = verifyFinalPayment(spend, rec, nil); err != nil {
			return spend, err
		}
		return spend, nil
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
	if err := verifyFinalPayment(spend, rec, &signedTemplateTx); err != nil {
		return spend, err
	}
	return spend, nil
}

// 直播发布独立于 Connect 付款，使用其自身冻结的模板。
func verifyFinalMapPayment(spend *wallet.SpendResult, expected mapv1.TemplateTx, network string) error {
	return verifyFinalPayment(spend, connect.PaymentRecord{Network: network, FeeSats: spend.Fee, ChangeSats: spend.Change}, &expected)
}

// 对实际签名原文清空解锁脚本，与审批时的完整模板核对。MAP 只允许回填已核验的作者签名。
func verifyFinalPayment(spend *wallet.SpendResult, rec connect.PaymentRecord, signedMap *mapv1.TemplateTx) error {
	tx, err := transaction.NewTransactionFromHex(spend.RawHex)
	if err != nil {
		return err
	}
	actual := mapv1.TemplateFromTransaction(tx, nil)
	got, err := mapv1.BuildTemplate(actual)
	if err != nil {
		return err
	}
	if signedMap != nil {
		want, err := mapv1.BuildTemplate(*signedMap)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, want) || !mapv1.Verify(actual, rec.Network) {
			return errors.New("最终 MAP 交易与批准的计划不一致")
		}
	} else {
		digest := sha256.Sum256(got)
		if !strings.EqualFold(hex.EncodeToString(digest[:]), rec.TemplateDigest) || !strings.EqualFold(hex.EncodeToString(got), rec.RawHex) {
			return errors.New("最终付款与批准的计划不一致")
		}
	}
	var balance uint64
	for _, input := range spend.Inputs {
		balance += input.Value
	}
	for _, out := range actual.Outputs {
		if out.Amount > balance {
			return errors.New("付款输出超过输入")
		}
		balance -= out.Amount
	}
	if balance != spend.Fee || balance != rec.FeeSats || spend.Change != rec.ChangeSats {
		return errors.New("最终交易矿工费或找零不一致")
	}
	return nil
}

// execPaymentApproved 执行已批准的付款：复核原授权及运行代际后，对原计划广播，不重新选币。
// 审批绑定不可替换的付款记录与计划摘要：核对 paymentKey、requestDigest 与冻结值，
// 计划被替换则拒绝，要求重新确认。
func (d *Daemon) execPaymentApproved(ctx context.Context, approval connect.Approval, rec connect.PaymentRecord, held *heldPayment) (any, map[string][]byte, *kmapi.ErrorDetail) {
	// 认领时即从待批池取走。旧执行只释放本次冻结，不依赖 App 行是否仍存在。
	if held != nil {
		defer func() {
			if held.spend == nil {
				releaseHeldPayment(held)
			} else if held.release != nil {
				held.release()
			}
		}()
	}
	keyRaw := rec.Key
	if rec.ApprovalID != approval.ID || rec.PaymentID == "" {
		return nil, nil, errDetail(kmapi.ErrNotFound, "原付款不存在")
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
	if rec.Status != connect.PaymentPending {
		return d.paymentResultFromRecord(rec), nil, nil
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
	if held == nil || held.prepared == nil {
		d.convergePaymentNotSigned(rec, "held-missing")
		return nil, nil, errDetail(kmapi.ErrInternal, "付款计划不可用，需重新确认")
	}
	if held.prepared.Transaction.Hex() != rec.RawHex {
		return nil, nil, errDetail(kmapi.ErrStateConflict, "付款计划已变化，需重新确认")
	}
	if rerr := d.recheckQuoteAtExecution(ctx, rec); rerr != nil {
		d.convergePaymentNotSigned(rec, "quote-invalid")
		return nil, nil, errDetail(kmapi.ErrBadRequest, rerr.Error())
	}
	// 广播前提交点复核：授权在执行入口校验后被撤销则收敛为未提交并释放冻结，
	// 绝不在撤销后广播。此处不再重新选币，签名仅在复核通过后发生。
	if _, rerr := d.recheckAuthLive(rec.AuthorizationID); rerr != nil {
		d.convergePaymentNotSigned(rec, "auth-invalid")
		return nil, nil, rerr
	}
	signedSpend, serr := d.signPreparedPayment(rec, held)
	if serr != nil {
		if signedSpend != nil {
			// 已签名但最终核对失败，保留资金责任，禁止进入广播路径。
			held.spend = signedSpend
			held.prepared = nil
			failed := rec
			failed.Status = connect.PaymentUnknown
			failed.Reason = "signed-plan-mismatch"
			failed.RawHex = signedSpend.RawHex
			failed.Txid = signedSpend.TxID
			if ok, _, err := d.connectMgr.Payments().PutIfUnchanged(keyRaw, rec, failed); err != nil {
				d.enqueuePaymentWrite(keyRaw, paymentRetryOp{op: "put", base: rec, next: failed})
			} else if !ok {
				return nil, nil, errDetail(kmapi.ErrStateConflict, "已签付款核对失败且记录已变化，未广播")
			}
			return nil, nil, errDetail(kmapi.ErrInternal, serr.Error())
		}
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
	if broadcastErr != nil {
		status, reason := classifyBroadcastErr(broadcastErr)
		updated := rec
		updated.Status = status
		updated.Reason = reason
		// 条件更新：期间被并发推进则返回当前记录，不覆盖；
		// 存储失败则排队后台重试，并返回已取得的广播结果（不得把旧 pending 当作执行结果缓存）。
		if ok, _, err := d.connectMgr.Payments().PutIfUnchanged(keyRaw, rec, updated); err != nil {
			d.enqueuePaymentWrite(keyRaw, paymentRetryOp{op: "put", base: rec, next: updated})
			return d.paymentResultFromRecord(updated), nil, nil
		} else if !ok {
			if curRec, found := d.connectMgr.Payments().Get(keyRaw); found {
				return d.paymentResultFromRecord(curRec), nil, nil
			}
			return nil, nil, errDetail(kmapi.ErrInternal, "付款状态更新失败")
		}
		rec = updated
		return d.paymentResultFromRecord(rec), nil, nil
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
		return d.paymentResultFromRecord(updated), nil, nil
	} else if !ok {
		if curRec, found := d.connectMgr.Payments().Get(keyRaw); found {
			return d.paymentResultFromRecord(curRec), nil, nil
		}
		return nil, nil, errDetail(kmapi.ErrInternal, "付款状态更新失败")
	}
	rec = updated
	return d.paymentResultFromRecord(rec), nil, nil
}

// 仅更新仍属于本次执行的记录。冻结由执行实例独立收尾。
func (d *Daemon) convergePaymentNotSigned(rec connect.PaymentRecord, reason string) {
	if rec.Status != connect.PaymentPending {
		return
	}
	updated := rec
	updated.Status = connect.PaymentNotSigned
	updated.Reason = reason
	if _, _, err := d.connectMgr.Payments().PutIfUnchanged(rec.Key, rec, updated); err != nil {
		d.enqueuePaymentWrite(rec.Key, paymentRetryOp{op: "put", base: rec, next: updated})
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
	return d.paymentResultFromRecord(rec), nil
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
	if !ok || rec.ApprovalID != approval.ID {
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
		if held, has := d.deleteHeld(rec.PaymentID); has && held != nil {
			releaseHeldPayment(held)
		}
		return
	} else if !ok {
		return
	}
	if held, has := d.deleteHeld(rec.PaymentID); has && held != nil {
		// 释放冻结输入，不广播。
		releaseHeldPayment(held)
	}
}

var _ = json.Marshal
var _ = fmt.Sprintf
