package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/KeymasterConnect/go"
	"github.com/bsv8/keymaster.cc-bitfs/output"
	"github.com/bsv8/keymaster.cc-bitfs/store"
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

// execMsFileImportApproved 执行已批准的文件导入：复核原授权后入仓。
func (d *Daemon) execMsFileImportApproved(ctx context.Context, a connect.Approval) (any, map[string][]byte, *kmapi.ErrorDetail) {
	auth, perr := d.validateConnectAuth(a.AuthorizationID, a.Origin)
	if perr != nil {
		return nil, nil, perr
	}
	if auth.Origin != a.Origin {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "来源与原授权不一致")
	}
	if _, rerr := d.recheckAuthLive(a.AuthorizationID); rerr != nil {
		return nil, nil, rerr
	}
	return d.execMsFileImport(ctx, auth, a.Params, a.ReqBinaries)
}

// execMsFileImport 将已批准导入的内容按种子分块暂存并经 output assembler 完成装配，
// 入默认下载根（与下载完成同一路径）；重复导入同一内容明确拒绝。
func (d *Daemon) execMsFileImport(ctx context.Context, auth connect.Auth, params map[string]any, attachments map[string][]byte) (any, map[string][]byte, *kmapi.ErrorDetail) {
	fileName, _ := params["fileName"].(string)
	if fileName == "" {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "fileName 不能为空")
	}
	content, ok := attachments["content"]
	if !ok && len(attachments) == 1 {
		// 导入参数只有一个二进制内容附件，键名不可靠时取唯一附件（与 cipher 路径一致）。
		for _, v := range attachments {
			content, ok = v, true
		}
	}
	if !ok {
		keys := make([]string, 0, len(attachments))
		for k := range attachments {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return nil, nil, errDetail(kmapi.ErrBadRequest, "附件缺失: keys="+strings.Join(keys, ","))
	}
	if len(content) == 0 {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "不支持空内容导入")
	}
	info, _, err := d.store.Snapshot()
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	var rootPath string
	for _, r := range info.Roots {
		if r.ID == info.DefaultDownloadRootID {
			rootPath = r.Path
			break
		}
	}
	if rootPath == "" {
		return nil, nil, errDetail(kmapi.ErrInternal, "没有默认下载根，请先配置")
	}
	// 种子算法与应用单资源引用一致：256 KiB 分块 SHA-256 拼接后取摘要。
	const blockSize = 256 * 1024
	var seed []byte
	var blockHashes []string
	for off := 0; off < len(content); off += blockSize {
		end := min(off+blockSize, len(content))
		digest := sha256.Sum256(content[off:end])
		seed = append(seed, digest[:]...)
		blockHashes = append(blockHashes, hex.EncodeToString(digest[:]))
	}
	seedHashSum := sha256.Sum256(seed)
	seedHashHex := hex.EncodeToString(seedHashSum[:])
	clientRoot := filepath.Join(d.layout.DownloadDir, seedHashHex)
	workStore, err := store.Open(clientRoot)
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	assembler, err := output.New(workStore, rootPath)
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	final, ferr := assembler.Final()
	if ferr != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, ferr.Error())
	}
	if final != nil {
		// 重复内容：以 STATE_CONFLICT 结构化分类上行，由 CLI Web 映射为公开的 msfile_already_exists。
		return nil, nil, errDetail(kmapi.ErrStateConflict, "文件已存在：相同内容已入仓")
	}
	if err := workStore.SaveExact(output.SeedStagingPath, seed); err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	for i, h := range blockHashes {
		block := content[i*blockSize : min((i+1)*blockSize, len(content))]
		if err := workStore.SaveExact("staging/"+h, block); err != nil {
			return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
		}
	}
	if _, err := assembler.Complete(ctx, seedHashHex, fileName); err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	return map[string]any{"seedHashHex": seedHashHex}, nil, nil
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
	case "msfile.import":
		tmp := connect.Approval{
			ID: "auto-" + requestID, TransportRequestID: requestID,
			Method: method, Params: snap, Origin: origin,
			AuthorizationID: auth.AuthorizationID,
			ReqBinaries:     copyBinaries(attachments),
		}
		return d.execMsFileImportApproved(withAuto(ctx), tmp)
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
