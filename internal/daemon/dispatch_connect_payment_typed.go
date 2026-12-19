package daemon

// 类型化付款解析与协议解释（与浏览器钱包解释器结论一致）：
// validate → build → parse/explain；CLI 保持逐笔人工审批，差异仅限自动能力，
// 不简化协议验证、构造结果与验签结论。非法请求直接拒绝，不进审批。
import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/adraffy/go-ens-normalize/ensip15"
	secp256k1 "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/ripemd160"

	"github.com/bsv8/keymaster.cc-cli/internal/appconfig"
	"github.com/bsv8/keymaster.cc-cli/internal/connect"
	"github.com/bsv8/keymaster.cc-cli/internal/mapv1"
)

const (
	paymentKindOrdinary = "ordinary"
	paymentKindMap      = "map-publication"
	paymentKindQuote    = "domain-registration-quote"
	paymentKindOrder    = "domain-order-payment"

	protocolBmap  = "bmap"
	protocolQuote = "keymaster.domain.registration-quote"
	protocolOrder = "keymaster.domain.order"
	protocolMapV1 = 1
)

var (
	hash64Pattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	signaturePattern = regexp.MustCompile(`^[0-9a-f]{128}$`)
	orderIDPattern   = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// paymentInterpretation 为整笔结构化解释事实（识别/自动资格/含数据/附签独立表达）。
type paymentInterpretation struct {
	Identified             bool     `json:"identified"`
	AutoEligibleByProtocol bool     `json:"autoEligibleByProtocol"`
	HasData                bool     `json:"hasData"`
	Signing                string   `json:"signing"`
	BusinessType           string   `json:"businessType"`
	SummaryKind            string   `json:"summaryKind,omitempty"`
	UnknownReasons         []string `json:"unknownReasons,omitempty"`
}

type typedPaymentContext struct {
	Network                      string
	WalletPublicKeyHex           string
	Origin                       string
	TrustedPublisherPublicKeyHex string
	// CurrentHeight 为钱包可信来源的当前链尖高度（仅域名报价）；HeightKnown=false 时报价停放。
	CurrentHeight int64
	HeightKnown   bool
}

type parsedTypedPayment struct {
	ClientRequestID string
	Outputs         []connect.PaymentOutput
	Kind            string
	ProtocolVersion int
	MapPlan         *connect.MapPublicationPlan
	QuotePlan       *connect.DomainRegistrationQuotePlan
	OrderPlan       *connect.DomainOrderPlan
	Interpretation  paymentInterpretation
}

type typedOutput struct {
	Kind       string // p2pkh | p2pk | multisig | data
	Amount     uint64
	Address    string
	PublicKey  string
	Threshold  int
	PublicKeys []string
	Protocol   string
	MapData    mapv1.PublicationData
	Quote      connect.DomainRegistrationQuotePlan
	OrderID    string
}

func onlyKeys(m map[string]any, allowed ...string) bool {
	set := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		set[k] = true
	}
	for k := range m {
		if !set[k] {
			return false
		}
	}
	return true
}

// paymentAmountValue 解析非负安全整数（JSON 数字或 Go 整数）。
func paymentAmountValue(v any) (uint64, bool) {
	switch n := v.(type) {
	case float64:
		if n != float64(int64(n)) || n < 0 || n > 9007199254740991 {
			return 0, false
		}
		return uint64(n), true
	case int:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case int64:
		if n < 0 || n > 9007199254740991 {
			return 0, false
		}
		return uint64(n), true
	case uint64:
		if n > 9007199254740991 {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// decodeBase58Check 解码 Base58Check 并校验和，返回完整 25 字节。
func decodeBase58Check(address string) ([]byte, error) {
	if len(address) < 1 || len(address) > 35 {
		return nil, fmt.Errorf("地址非法")
	}
	// 逐字节大数除法解码。
	data := []byte(address)
	zeros := 0
	for zeros < len(data) && data[zeros] == '1' {
		zeros++
	}
	size := len(data)*733/1000 + 1
	decoded := make([]byte, size)
	for _, ch := range data {
		idx := strings.IndexByte(base58Alphabet, ch)
		if idx < 0 {
			return nil, fmt.Errorf("地址非法")
		}
		carry := idx
		for i := size - 1; i >= 0; i-- {
			carry += 58 * int(decoded[i])
			decoded[i] = byte(carry % 256)
			carry /= 256
		}
		if carry != 0 {
			return nil, fmt.Errorf("地址非法")
		}
	}
	// 去掉前导零（zeros 单独补回）。
	start := 0
	for start < len(decoded) && decoded[start] == 0 {
		start++
	}
	body := decoded[start:]
	out := make([]byte, zeros+len(body))
	copy(out[zeros:], body)
	if len(out) != 25 {
		return nil, fmt.Errorf("地址非法")
	}
	payload, checksum := out[:21], out[21:]
	h1 := sha256.Sum256(payload)
	h2 := sha256.Sum256(h1[:])
	for i := 0; i < 4; i++ {
		if checksum[i] != h2[i] {
			return nil, fmt.Errorf("地址校验和错误")
		}
	}
	return out, nil
}

// p2pkhHash160 返回当前网络的 P2PKH hash160；版本或网络不匹配拒绝。
func p2pkhHash160(address, network string) ([]byte, error) {
	raw, err := decodeBase58Check(address)
	if err != nil {
		return nil, err
	}
	var want byte
	switch network {
	case "main":
		want = 0x00
	case "test":
		want = 0x6f
	default:
		return nil, fmt.Errorf("网络非法")
	}
	if raw[0] != want {
		return nil, fmt.Errorf("P2PKH 地址网络不匹配")
	}
	return raw[1:21], nil
}

func p2pkhScriptHex(address, network string) (string, error) {
	hash, err := p2pkhHash160(address, network)
	if err != nil {
		return "", err
	}
	return "76a914" + hex.EncodeToString(hash) + "88ac", nil
}

func p2pkScriptHex(publicKeyHex string) (string, error) {
	if !appconfig.ValidCompressedPublicKeyHex(publicKeyHex) {
		return "", fmt.Errorf("压缩公钥非法")
	}
	return "21" + publicKeyHex + "ac", nil
}

func multisigScriptHex(threshold int, publicKeys []string) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "%02x", 0x50+threshold)
	for _, key := range publicKeys {
		if !appconfig.ValidCompressedPublicKeyHex(key) {
			return "", fmt.Errorf("压缩公钥非法")
		}
		b.WriteString("21" + key)
	}
	fmt.Fprintf(&b, "%02xae", 0x50+len(publicKeys))
	return b.String(), nil
}

func multisigContainsWallet(publicKeys []string, walletPublicKeyHex string) bool {
	for _, key := range publicKeys {
		if strings.EqualFold(key, walletPublicKeyHex) {
			return true
		}
	}
	return false
}

func (o typedOutput) recipientScript(network string) (string, error) {
	switch o.Kind {
	case "p2pkh":
		return p2pkhScriptHex(o.Address, network)
	case "p2pk":
		return p2pkScriptHex(o.PublicKey)
	case "multisig":
		return multisigScriptHex(o.Threshold, o.PublicKeys)
	}
	return "", fmt.Errorf("非收款输出")
}

// validQuoteName 与 keymaster-domain-protocol NormalizeName 同口径：单标签且规范化原样。
func validQuoteName(name string) bool {
	if name == "" || len(name) > 255 || !utf8.ValidString(name) || strings.Contains(name, ".") {
		return false
	}
	normalized, err := ensip15.Shared().Normalize(name)
	return err == nil && normalized == name && normalized != "" && len(normalized) <= 255 && !strings.Contains(normalized, ".")
}

func quoteInteger(value uint64) []byte {
	var out []byte
	for value >= 128 {
		out = append(out, byte(value%128+128))
		value /= 128
	}
	return append(out, byte(value))
}

// quoteDataBytes 为规范报价数据字节（kmd | 0x01 | amount | stopHeight | years | buyer | name）。
func quoteDataBytes(q connect.DomainRegistrationQuotePlan) []byte {
	buyer, _ := hex.DecodeString(q.BuyerPublicKeyHex)
	out := []byte{0x6b, 0x6d, 0x64, 0x01}
	out = append(out, quoteInteger(q.Amount)...)
	out = append(out, quoteInteger(q.StopHeight)...)
	out = append(out, byte(q.Years))
	out = append(out, buyer...)
	out = append(out, []byte(q.Name)...)
	return out
}

func quoteScriptHex(q connect.DomainRegistrationQuotePlan) string {
	sig, _ := hex.DecodeString(q.Signature)
	payload := append(quoteDataBytes(q), sig...)
	var push []byte
	switch {
	case len(payload) <= 75:
		push = []byte{byte(len(payload))}
	case len(payload) <= 255:
		push = []byte{0x4c, byte(len(payload))}
	default:
		push = []byte{0x4d, byte(len(payload) & 0xff), byte(len(payload) >> 8)}
	}
	return "006a" + hex.EncodeToString(append(push, payload...))
}

func verifyQuoteSignature(q connect.DomainRegistrationQuotePlan, publisherPublicKeyHex string) bool {
	pubRaw, err := hex.DecodeString(publisherPublicKeyHex)
	if err != nil {
		return false
	}
	pub, err := secp256k1.ParsePubKey(pubRaw)
	if err != nil {
		return false
	}
	sig, err := hex.DecodeString(q.Signature)
	if err != nil || len(sig) != 64 {
		return false
	}
	var r, s secp256k1.ModNScalar
	if r.SetByteSlice(sig[:32]) || s.SetByteSlice(sig[32:]) || r.IsZero() || s.IsZero() || s.IsOverHalfOrder() {
		return false
	}
	digest := sha256.Sum256(quoteDataBytes(q))
	return ecdsa.NewSignature(&r, &s).Verify(digest[:], pub)
}

// parseTypedOutput 结构校验单个 typed 输出（字段白名单、格式、金额），不做网络/身份相关判定。
func parseTypedOutput(item any, index int) (typedOutput, error) {
	var out typedOutput
	m, ok := item.(map[string]any)
	if !ok {
		return out, fmt.Errorf("outputs[%d] 非法", index)
	}
	typ, _ := m["type"].(string)
	switch typ {
	case "p2pkh":
		if !onlyKeys(m, "type", "amount", "address") {
			return out, fmt.Errorf("outputs[%d] 含不支持字段", index)
		}
		amount, ok := paymentAmountValue(m["amount"])
		if !ok {
			return out, fmt.Errorf("outputs[%d].amount 必须是非负安全整数", index)
		}
		address, ok := m["address"].(string)
		if !ok {
			return out, fmt.Errorf("outputs[%d].address 非法", index)
		}
		if _, err := decodeBase58Check(address); err != nil {
			return out, fmt.Errorf("outputs[%d].address: %v", index, err)
		}
		out.Kind, out.Amount, out.Address = "p2pkh", amount, address
		return out, nil
	case "p2pk":
		if !onlyKeys(m, "type", "amount", "publicKey") {
			return out, fmt.Errorf("outputs[%d] 含不支持字段", index)
		}
		amount, ok := paymentAmountValue(m["amount"])
		if !ok {
			return out, fmt.Errorf("outputs[%d].amount 必须是非负安全整数", index)
		}
		pub, ok := m["publicKey"].(string)
		if !ok || !appconfig.ValidCompressedPublicKeyHex(pub) {
			return out, fmt.Errorf("outputs[%d].publicKey 非法", index)
		}
		out.Kind, out.Amount, out.PublicKey = "p2pk", amount, pub
		return out, nil
	case "multisig":
		if !onlyKeys(m, "type", "amount", "threshold", "publicKeys") {
			return out, fmt.Errorf("outputs[%d] 含不支持字段", index)
		}
		amount, ok := paymentAmountValue(m["amount"])
		if !ok {
			return out, fmt.Errorf("outputs[%d].amount 必须是非负安全整数", index)
		}
		thresholdRaw, ok := paymentAmountValue(m["threshold"])
		if !ok || thresholdRaw < 1 || thresholdRaw > 16 {
			return out, fmt.Errorf("outputs[%d].threshold 非法", index)
		}
		rawKeys, ok := m["publicKeys"].([]any)
		if !ok || len(rawKeys) < 1 || len(rawKeys) > 16 {
			return out, fmt.Errorf("outputs[%d].publicKeys 非法", index)
		}
		seen := map[string]bool{}
		pubkeys := make([]string, 0, len(rawKeys))
		for _, raw := range rawKeys {
			key, ok := raw.(string)
			if !ok || !appconfig.ValidCompressedPublicKeyHex(key) {
				return out, fmt.Errorf("outputs[%d].publicKeys 非法", index)
			}
			if seen[key] {
				return out, fmt.Errorf("outputs[%d].publicKeys 不得重复", index)
			}
			seen[key] = true
			pubkeys = append(pubkeys, key)
		}
		if int(thresholdRaw) > len(pubkeys) {
			return out, fmt.Errorf("outputs[%d].threshold 超过公钥数量", index)
		}
		out.Kind, out.Amount, out.Threshold, out.PublicKeys = "multisig", amount, int(thresholdRaw), pubkeys
		return out, nil
	case "data":
		if !onlyKeys(m, "type", "amount", "protocol", "version", "data") {
			return out, fmt.Errorf("outputs[%d] 含不支持字段", index)
		}
		amount, ok := paymentAmountValue(m["amount"])
		if !ok || amount != 0 {
			return out, fmt.Errorf("outputs[%d] 数据输出金额必须为 0", index)
		}
		protocol, ok := m["protocol"].(string)
		if !ok {
			return out, fmt.Errorf("outputs[%d].protocol 非法", index)
		}
		version, ok := paymentAmountValue(m["version"])
		if !ok || version != 1 {
			return out, fmt.Errorf("outputs[%d] 不支持的数据协议版本", index)
		}
		dataMap, ok := m["data"].(map[string]any)
		if !ok {
			return out, fmt.Errorf("outputs[%d].data 非法", index)
		}
		out.Kind, out.Amount, out.Protocol = "data", 0, protocol
		switch protocol {
		case protocolBmap:
			if !onlyKeys(dataMap, "type", "format", "content", "father") {
				return out, fmt.Errorf("outputs[%d].data 含不支持字段", index)
			}
			var data mapv1.PublicationData
			hasFather := false
			for k, v := range dataMap {
				s, ok := v.(string)
				if !ok {
					return out, fmt.Errorf("outputs[%d].data 字段必须是字符串", index)
				}
				switch k {
				case "type":
					data.Type = s
				case "format":
					data.Format = s
				case "content":
					data.Content = s
				case "father":
					hasFather = true
					data.Father = s
				}
			}
			// post 不得出现 father 字段（空字符串也算出现），reply 必须出现。
			if data.Type == "post" && hasFather {
				return out, fmt.Errorf("MAP post 不得携带 father")
			}
			if data.Type == "reply" && !hasFather {
				return out, fmt.Errorf("MAP reply 必须携带 father")
			}
			if err := data.Validate(); err != nil {
				return out, err
			}
			out.MapData = data
			return out, nil
		case protocolQuote:
			if !onlyKeys(dataMap, "name", "amount", "stopHeight", "years", "buyerPublicKeyHex", "signature") {
				return out, fmt.Errorf("outputs[%d].data 含不支持字段", index)
			}
			name, ok := dataMap["name"].(string)
			if !ok || !validQuoteName(name) {
				return out, fmt.Errorf("outputs[%d].data.name 非法", index)
			}
			amountQ, ok := paymentAmountValue(dataMap["amount"])
			if !ok || amountQ < 1 {
				return out, fmt.Errorf("outputs[%d].data.amount 非法", index)
			}
			stopHeight, ok := paymentAmountValue(dataMap["stopHeight"])
			if !ok || stopHeight < 1 {
				return out, fmt.Errorf("outputs[%d].data.stopHeight 非法", index)
			}
			years, ok := paymentAmountValue(dataMap["years"])
			if !ok || years < 1 || years > 100 {
				return out, fmt.Errorf("outputs[%d].data.years 非法", index)
			}
			buyer, ok := dataMap["buyerPublicKeyHex"].(string)
			if !ok || !appconfig.ValidCompressedPublicKeyHex(buyer) {
				return out, fmt.Errorf("outputs[%d].data.buyerPublicKeyHex 非法", index)
			}
			signature, ok := dataMap["signature"].(string)
			if !ok || !signaturePattern.MatchString(signature) {
				return out, fmt.Errorf("outputs[%d].data.signature 非法", index)
			}
			out.Quote = connect.DomainRegistrationQuotePlan{
				Name: name, Amount: amountQ, StopHeight: stopHeight, Years: int(years),
				BuyerPublicKeyHex: buyer, Signature: signature,
			}
			return out, nil
		case protocolOrder:
			if !onlyKeys(dataMap, "orderId") {
				return out, fmt.Errorf("outputs[%d].data 含不支持字段", index)
			}
			orderID, ok := dataMap["orderId"].(string)
			if !ok || !orderIDPattern.MatchString(orderID) {
				return out, fmt.Errorf("outputs[%d].data.orderId 非法", index)
			}
			out.OrderID = orderID
			return out, nil
		}
		return out, fmt.Errorf("outputs[%d].protocol 不支持", index)
	}
	return out, fmt.Errorf("outputs[%d].type 不支持", index)
}

func parseTypedOutputs(params map[string]any) (string, []typedOutput, error) {
	rawID, ok := params["clientRequestId"].(string)
	if !ok || len(rawID) < 1 || len(rawID) > 128 {
		return "", nil, fmt.Errorf("clientRequestId 非法")
	}
	for _, c := range rawID {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == ':' || c == '-') {
			return "", nil, fmt.Errorf("clientRequestId 非法")
		}
	}
	// 顶层可携带内部快照附加字段（如 activityOperationId）；SDK/Receiver 已拒绝公开多余字段，
	// outputs 每项字段在 parseTypedOutput 内严格白名单校验。
	arr, ok := params["outputs"].([]any)
	if !ok || len(arr) == 0 {
		return "", nil, fmt.Errorf("outputs 必须是非空数组")
	}
	outputs := make([]typedOutput, 0, len(arr))
	for i, item := range arr {
		o, err := parseTypedOutput(item, i)
		if err != nil {
			return "", nil, err
		}
		outputs = append(outputs, o)
	}
	if err := validateTypedCombo(outputs); err != nil {
		return "", nil, err
	}
	return rawID, outputs, nil
}

func validateTypedCombo(outputs []typedOutput) error {
	dataCount := 0
	dataIndex := -1
	for i, o := range outputs {
		if o.Kind == "data" {
			dataCount++
			dataIndex = i
		}
	}
	if dataCount > 1 {
		return fmt.Errorf("payment.pay 至多包含一个数据输出")
	}
	if dataCount == 0 {
		return nil
	}
	data := outputs[dataIndex]
	switch data.Protocol {
	case protocolBmap:
		if len(outputs) != 1 {
			return fmt.Errorf("BMAP 发布必须且只能包含一个输出")
		}
	case protocolQuote:
		if len(outputs) != 2 || dataIndex != 1 || outputs[0].Kind != "p2pkh" {
			return fmt.Errorf("域名注册报价输出须为 [p2pkh 付款, data]")
		}
		if outputs[0].Amount != outputs[1].Quote.Amount {
			return fmt.Errorf("域名注册报价付款金额与报价金额不一致")
		}
	case protocolOrder:
		if len(outputs) != 2 || dataIndex != 1 {
			return fmt.Errorf("域名订单输出须为 [收款输出, data]")
		}
	}
	return nil
}

// validateTypedPaymentParams 结构校验（审批入队阶段）：类型/字段/组合/格式。
// 身份绑定与验签在执行前构造阶段完成（见 parseTypedPayment），结论一致。
func validateTypedPaymentParams(params map[string]any) error {
	_, _, err := parseTypedOutputs(params)
	return err
}

// parseTypedPayment 完整校验并具体化：构造脚本与协议计划；非法直接拒绝。
func parseTypedPayment(params map[string]any, ctx typedPaymentContext) (parsedTypedPayment, error) {
	var result parsedTypedPayment
	id, typed, err := parseTypedOutputs(params)
	if err != nil {
		return result, err
	}
	return buildTypedPayment(id, typed, ctx)
}

func buildTypedPayment(id string, typed []typedOutput, ctx typedPaymentContext) (parsedTypedPayment, error) {
	var result parsedTypedPayment
	result.ClientRequestID = id
	dataIndex := -1
	for i, o := range typed {
		if o.Kind == "data" {
			dataIndex = i
		}
	}
	if dataIndex < 0 {
		// 普通收款组合。
		concrete := make([]connect.PaymentOutput, 0, len(typed))
		for _, o := range typed {
			scriptHex, err := o.recipientScript(ctx.Network)
			if err != nil {
				return result, err
			}
			concrete = append(concrete, connect.PaymentOutput{Amount: o.Amount, Script: scriptHex})
		}
		result.Outputs = concrete
		result.Kind = paymentKindOrdinary
		interp := paymentInterpretation{
			Identified: true, AutoEligibleByProtocol: true, HasData: false,
			Signing: "none", BusinessType: paymentKindOrdinary,
		}
		// 与浏览器一致：包含本钱包参与的多签不能认定业务类型（保持自动资格为假）。
		for i, o := range typed {
			if o.Kind == "multisig" && multisigContainsWallet(o.PublicKeys, ctx.WalletPublicKeyHex) {
				interp.Identified = false
				interp.AutoEligibleByProtocol = false
				interp.BusinessType = "unknown"
				interp.UnknownReasons = append(interp.UnknownReasons, fmt.Sprintf("输出 %d：包含本钱包参与的多签，无法从脚本认定业务类型", i))
			}
		}
		result.Interpretation = interp
		return result, nil
	}
	data := typed[dataIndex]
	switch data.Protocol {
	case protocolBmap:
		author := strings.ToLower(ctx.WalletPublicKeyHex)
		scriptBytes, err := mapv1.BuildScript(data.MapData, author, mapv1.PlaceholderSignature)
		if err != nil {
			return result, err
		}
		result.Outputs = []connect.PaymentOutput{{Amount: 0, Script: hex.EncodeToString(scriptBytes)}}
		result.Kind = paymentKindMap
		result.ProtocolVersion = protocolMapV1
		result.MapPlan = &connect.MapPublicationPlan{
			Type: data.MapData.Type, Format: data.MapData.Format, Content: data.MapData.Content,
			Father: data.MapData.Father, AuthorPublicKeyHex: author,
		}
		summary := "MAP 文章发布"
		if data.MapData.Type == "reply" {
			summary = "MAP 回复发布"
		} else if strings.HasPrefix(data.MapData.Format, "application/") {
			summary = "MAP 数据引用发布"
		}
		result.Interpretation = paymentInterpretation{
			Identified: true, AutoEligibleByProtocol: true, HasData: true,
			Signing: "wallet-sign", BusinessType: paymentKindMap, SummaryKind: summary,
		}
		return result, nil
	case protocolQuote:
		payment := typed[0]
		q := data.Quote
		paymentScript, err := p2pkhScriptHex(payment.Address, ctx.Network)
		if err != nil {
			return result, err
		}
		verified, err := verifyRegistrationPayment(q, payment, ctx)
		if err != nil {
			return result, err
		}
		q.Verified = verified
		q.PublisherPublicKeyHex = strings.ToLower(ctx.TrustedPublisherPublicKeyHex)
		q.PublisherAddress = payment.Address
		result.Outputs = []connect.PaymentOutput{
			{Amount: payment.Amount, Script: paymentScript},
			{Amount: 0, Script: quoteScriptHex(q)},
		}
		result.Kind = paymentKindQuote
		result.ProtocolVersion = 1
		plan := q
		result.QuotePlan = &plan
		interp := paymentInterpretation{
			Identified: true, AutoEligibleByProtocol: verified, HasData: true,
			Signing: "existing-proof", BusinessType: paymentKindQuote, SummaryKind: "域名注册付款",
		}
		if !verified {
			interp.UnknownReasons = []string{fmt.Sprintf("域名注册报价 %s %d 年 %d sat（买方 %s…，截止高度 %d；发布者身份及报价未经验证）",
				q.Name, q.Years, q.Amount, q.BuyerPublicKeyHex[:10], q.StopHeight)}
		}
		result.Interpretation = interp
		return result, nil
	case protocolOrder:
		recipient := typed[0]
		recipientScript, err := recipient.recipientScript(ctx.Network)
		if err != nil {
			return result, err
		}
		result.Outputs = []connect.PaymentOutput{
			{Amount: recipient.Amount, Script: recipientScript},
			{Amount: 0, Script: "006a10" + data.OrderID},
		}
		result.Kind = paymentKindOrder
		result.ProtocolVersion = 1
		result.OrderPlan = &connect.DomainOrderPlan{OrderID: data.OrderID}
		orderReasons := []string{"域名订单付款标记，无法确认订单内容与收款业务"}
		if recipient.Kind == "multisig" && multisigContainsWallet(recipient.PublicKeys, ctx.WalletPublicKeyHex) {
			orderReasons = append(orderReasons, "输出 0：包含本钱包参与的多签，无法从脚本认定业务类型")
		}
		result.Interpretation = paymentInterpretation{
			Identified: true, AutoEligibleByProtocol: false, HasData: true,
			Signing: "none", BusinessType: paymentKindOrder,
			UnknownReasons: orderReasons,
		}
		return result, nil
	}
	return result, fmt.Errorf("不支持的数据协议")
}

// 首次构造和提交复核使用同一套校验。报价签名不覆盖实际付款地址。
func verifyRegistrationPayment(q connect.DomainRegistrationQuotePlan, payment typedOutput, ctx typedPaymentContext) (bool, error) {
	if !strings.EqualFold(q.BuyerPublicKeyHex, ctx.WalletPublicKeyHex) {
		return false, fmt.Errorf("注册报价买方与当前钱包不匹配")
	}
	if payment.Amount != q.Amount {
		return false, fmt.Errorf("注册报价金额与实际付款金额不一致")
	}
	if !ctx.HeightKnown {
		return false, fmt.Errorf("链高度不可用，停止提交")
	}
	if ctx.CurrentHeight >= int64(q.StopHeight) {
		return false, fmt.Errorf("注册报价已过期")
	}
	verified := false
	if ctx.TrustedPublisherPublicKeyHex != "" {
		if !verifyQuoteSignature(q, ctx.TrustedPublisherPublicKeyHex) {
			return false, fmt.Errorf("注册报价签名无效")
		}
		pubRaw, _ := hex.DecodeString(strings.ToLower(ctx.TrustedPublisherPublicKeyHex))
		ph := sha256.Sum256(pubRaw)
		rh := ripemd160.New()
		rh.Write(ph[:])
		recipientHash, err := p2pkhHash160(payment.Address, ctx.Network)
		if err != nil {
			return false, err
		}
		if hex.EncodeToString(recipientHash) != hex.EncodeToString(rh.Sum(nil)) {
			return false, fmt.Errorf("注册报价收款人与发布者不匹配")
		}
		verified = true
	}
	return verified, nil
}
