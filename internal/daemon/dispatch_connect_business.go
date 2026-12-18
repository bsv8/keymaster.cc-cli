package daemon

import (
	"context"
	"encoding/hex"
	"time"

	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/KeymasterConnect/go"
	domainintent "github.com/bsv8/keymaster.cc-cli/connectenvelope"
	"github.com/bsv8/keymaster.cc-cli/internal/connect"
)

// execIdentityGet 自动签发身份凭证：复核原授权与生命周期后签名 通用 CBOR 信封 v1。
// 信封为 [2, requestId(approvalId), aud, iat, exp, text, pubkeyBytes, projection, network]。
func (d *Daemon) execIdentityGet(ctx context.Context, a connect.Approval) (any, map[string][]byte, *kmapi.ErrorDetail) {
	if !d.isInitialized() {
		return nil, nil, errDetail(kmapi.ErrNotInitialized, "尚未初始化")
	}
	if d.isStopping() {
		return nil, nil, errDetail(kmapi.ErrStopping, "后台停止中")
	}
	// 执行前再次复核原授权和生命周期，不借新授权继续旧申请。
	auth, perr := d.validateConnectAuth(a.AuthorizationID, a.Origin)
	if perr != nil {
		return nil, nil, perr
	}
	// 执行仍核对创建时的具体授权与连接；同一 origin 共享数据不代表新连接可接管旧待办。
	if auth.Origin != a.Origin {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "来源与原授权不一致")
	}
	params := a.Params
	aud, _ := params["aud"].(string)
	if aud != a.Origin {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "aud 与来源不一致")
	}
	// 固定身份声明：时间由钱包生成，App 文本与 claim 请求不进入信封、不披露。
	now := time.Now().Unix()
	info, _, err := d.store.Snapshot()
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	d.mu.Lock()
	priv := append([]byte(nil), d.privateKey...)
	pub := d.publicKey
	locked := d.state != StateUnlocked
	d.mu.Unlock()
	if locked || len(priv) == 0 {
		return nil, nil, errDetail(kmapi.ErrLocked, "后台已锁定，请先解锁")
	}
	defer func() {
		for i := range priv {
			priv[i] = 0
		}
	}()
	// 签名前提交点复核：授权在执行入口校验后被撤销则拒绝签名。
	if _, rerr := d.recheckAuthLive(a.AuthorizationID); rerr != nil {
		return nil, nil, rerr
	}
	envelope, sig, resolved, err := connectenvelope.BuildIdentitySigned(priv, a.EnvelopeRequestID(), auth.AppPublicKeyHex, aud, pub, info.BsvNetwork, now, now+300)
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	pubBytes, _ := hex.DecodeString(pub)
	res := map[string]any{
		"resolvedClaims": resolved,
	}
	bins := map[string][]byte{
		"identityEnvelope": envelope,
		"signature":        sig,
		"subject":          pubBytes,
	}
	return res, bins, nil
}

// execIntentSign 执行已批准的意图签名：通用信封 v1，内容摘要必须与附件一致。
func (d *Daemon) execIntentSign(ctx context.Context, a connect.Approval) (any, map[string][]byte, *kmapi.ErrorDetail) {
	if !d.isInitialized() {
		return nil, nil, errDetail(kmapi.ErrNotInitialized, "尚未初始化")
	}
	if d.isStopping() {
		return nil, nil, errDetail(kmapi.ErrStopping, "后台停止中")
	}
	auth, perr := d.validateConnectAuth(a.AuthorizationID, a.Origin)
	if perr != nil {
		return nil, nil, perr
	}
	// 执行仍核对创建时的具体授权与连接；同一 origin 共享数据不代表新连接可接管旧待办。
	if auth.Origin != a.Origin {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "来源与原授权不一致")
	}
	params := a.Params
	aud, _ := params["aud"].(string)
	if aud != a.Origin {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "aud 与来源不一致")
	}
	// 时间与解释由钱包生成，App 文本不进入信封。
	now := time.Now().Unix()
	contentType, _ := params["contentType"].(string)
	// 空字节内容合法（SDK 允许零字节对象）：以键存在性判断缺失，不以长度判断。
	content, ok := a.ReqBinaries["content"]
	if !ok {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "附件缺失")
	}
	_ = content
	info, _, err := d.store.Snapshot()
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	d.mu.Lock()
	priv := append([]byte(nil), d.privateKey...)
	pub := d.publicKey
	locked := d.state != StateUnlocked
	d.mu.Unlock()
	if locked || len(priv) == 0 {
		return nil, nil, errDetail(kmapi.ErrLocked, "后台已锁定，请先解锁")
	}
	defer func() {
		for i := range priv {
			priv[i] = 0
		}
	}()
	// 签名前提交点复核：授权在执行入口校验后被撤销则拒绝签名。
	if _, rerr := d.recheckAuthLive(a.AuthorizationID); rerr != nil {
		return nil, nil, rerr
	}
	classification := domainintent.ClassifyDomainIntent(contentType, content, info.BsvNetwork, []string{auth.Origin})
	if classification.Kind == "invalid" {
		return nil, nil, errDetail(kmapi.ErrBadRequest, classification.Reason)
	}
	explanation := "Keymaster intent signature"
	if classification.Kind == "known" {
		explanation = classification.Explanation
	}
	envelope, sig, err := connectenvelope.BuildIntentSigned(priv, a.EnvelopeRequestID(), auth.AppPublicKeyHex, aud, pub, info.BsvNetwork, now, now+300, contentType, content, explanation)
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	res := map[string]any{}
	bins := map[string][]byte{
		"signedEnvelope": envelope,
		"signature":      sig,
	}
	return res, bins, nil
}

// execCipherApproved 执行已批准的加解密：复核原授权后走同一业务路径。
func (d *Daemon) execCipherApproved(ctx context.Context, a connect.Approval) (any, map[string][]byte, *kmapi.ErrorDetail) {
	auth, perr := d.validateConnectAuth(a.AuthorizationID, a.Origin)
	if perr != nil {
		return nil, nil, perr
	}
	if auth.Origin != a.Origin {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "来源与原授权不一致")
	}
	// 同一业务执行路径：直接复用现有加解密实现，附件来自审批快照。
	appCtx := WithAppCaller(ctx)
	if isAuto(ctx) {
		appCtx = withAuto(appCtx)
	}
	return d.execConnectCipher(appCtx, auth, a.Method, a.Params, a.ReqBinaries, a.Origin)
}

// execApprovedBusiness 为自动许可的直接执行入口：与审批认领走同一业务函数。
// 调用方已完成授权、能力、参数与许可校验；此处不再建待办，直接执行业务。
func (d *Daemon) execApprovedBusiness(ctx context.Context, auth connect.Auth, method string, snap map[string]any, attachments map[string][]byte, origin, requestID string) (any, map[string][]byte, *kmapi.ErrorDetail) {
	if requestID == "" {
		requestID = "auto"
	}
	switch method {
	case "identity.get":
		tmp := connect.Approval{
			ID: "auto-" + requestID, TransportRequestID: requestID,
			Method: method, Params: snap, Origin: origin,
			AuthorizationID: auth.AuthorizationID,
		}
		return d.execIdentityGet(withAuto(ctx), tmp)
	case "intent.sign":
		tmp := connect.Approval{
			ID: "auto-" + requestID, TransportRequestID: requestID,
			Method: method, Params: snap, Origin: origin,
			AuthorizationID: auth.AuthorizationID,
			ReqBinaries:     copyBinaries(attachments),
		}
		return d.execIntentSign(withAuto(ctx), tmp)
	case "cipher.encrypt", "cipher.decrypt":
		tmp := connect.Approval{
			ID: "auto-" + requestID, TransportRequestID: requestID,
			Method: method, Params: snap, Origin: origin,
			AuthorizationID: auth.AuthorizationID,
			ReqBinaries:     copyBinaries(attachments),
		}
		return d.execCipherApproved(withAuto(ctx), tmp)
	default:
		return nil, nil, errDetail(kmapi.ErrInternal, "未实现")
	}
}

func copyBinaries(m map[string][]byte) map[string][]byte {
	if m == nil {
		return nil
	}
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

// opConnectPaymentPayWithAuth 为手动路径的薄包装：与原冻结路径一致，仅确保审批携带原授权引用。
// 实际冻结逻辑仍在 opConnectPaymentPay 内（单次装配 staged 审批）。
// requestID 透传为审批的原传输请求 ID，供执行关联与排错。
func (d *Daemon) opConnectPaymentPayWithAuth(ctx context.Context, auth connect.Auth, params map[string]any, origin, requestID string) (any, map[string][]byte, *kmapi.ErrorDetail) {
	return d.opConnectPaymentPay(ctx, auth, params, origin, requestID)
}
