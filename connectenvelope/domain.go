package connectenvelope

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// DomainIntentContentType 为域名服务意图的内容类型。
const DomainIntentContentType = "application/vnd.keymaster.domain-intent+json"

type DomainClassification struct {
	Kind        string // known | unknown | invalid
	Action      string
	Explanation string
	Reason      string
	Service     string // unknown 且业务可解析但归属未确认时填写实际目标服务
}

var (
	domainRequestIDPattern = regexp.MustCompile(`^[a-zA-Z0-9._:-]{1,128}$`)
	domainPubkeyPattern    = regexp.MustCompile(`^(02|03)[0-9a-f]{64}$`)
	domainHex32Pattern     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	domainHex64Pattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	domainRecordKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*(\.[a-z][a-z0-9_-]*)+$`)
)

func decodeStrictJSON(raw []byte) (any, error) {
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("invalid utf8")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	value, err := readStrictValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data")
	}
	return value, nil
}

func readStrictValue(dec *json.Decoder, depth int) (any, error) {
	if depth > 16 {
		return nil, fmt.Errorf("too deep")
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			out := map[string]any{}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, _ := keyTok.(string)
				if _, exists := out[key]; exists {
					return nil, fmt.Errorf("duplicate key")
				}
				v, err := readStrictValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				out[key] = v
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return out, nil
		case '[':
			var out []any
			for dec.More() {
				v, err := readStrictValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return out, nil
		}
		return nil, fmt.Errorf("unexpected delim")
	default:
		return tok, nil
	}
}

func domainInt(value any, min, max int64) (int64, bool) {
	n, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	if err != nil || i < min || i > max {
		return 0, false
	}
	return i, true
}

func domainExactKeys(m map[string]any, required []string, optional ...string) bool {
	allowed := map[string]bool{}
	for _, k := range required {
		allowed[k] = true
		if _, ok := m[k]; !ok {
			return false
		}
	}
	for _, k := range optional {
		allowed[k] = true
	}
	for k := range m {
		if !allowed[k] {
			return false
		}
	}
	return true
}

func domainLabel(value any) (string, bool) {
	s, ok := value.(string)
	if !ok || s == "" || len(s) > 255 || strings.Contains(s, ".") {
		return "", false
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return "", false
		}
	}
	return s, true
}

func domainServiceOriginValid(value string) bool {
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Opaque != "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return u.Scheme+"://"+u.Host == value
}

func domainPubkeyValid(value any) bool {
	s, ok := value.(string)
	if !ok || !domainPubkeyPattern.MatchString(s) {
		return false
	}
	raw, err := hex.DecodeString(s)
	if err != nil {
		return false
	}
	_, err = secp.ParsePubKey(raw)
	return err == nil
}

func domainP2PKHAddress(value any, network string) bool {
	s, ok := value.(string)
	if !ok {
		return false
	}
	const alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	decoded := []byte{}
	for _, ch := range s {
		digit := strings.IndexRune(alphabet, ch)
		if digit < 0 {
			return false
		}
		carry := digit
		for i := 0; i < len(decoded); i++ {
			total := int(decoded[i])*58 + carry
			decoded[i] = byte(total & 0xff)
			carry = total >> 8
		}
		for carry > 0 {
			decoded = append(decoded, byte(carry&0xff))
			carry >>= 8
		}
	}
	leading := 0
	for leading < len(s) && s[leading] == '1' {
		leading++
	}
	full := make([]byte, leading+len(decoded))
	for i, b := range decoded {
		full[leading+len(decoded)-1-i] = b
	}
	if len(full) != 25 {
		return false
	}
	wantVersion := byte(0x00)
	if network == "test" {
		wantVersion = 0x6f
	}
	if full[0] != wantVersion {
		return false
	}
	h1 := sha256.Sum256(full[:21])
	h2 := sha256.Sum256(h1[:])
	return bytes.Equal(full[21:], h2[:4])
}

var domainTextKeys = map[string]bool{"alias": true, "description": true, "url": true, "email": true, "location": true, "notice": true, "keywords": true}

func domainValidateRecords(input map[string]any) *DomainClassification {
	bad := func(reason string) *DomainClassification { return &DomainClassification{Kind: "invalid", Reason: reason} }
	if !domainExactKeys(input, []string{"expectedRevision"}, "text", "avatar", "header") {
		return bad("公开资料字段不完整或含未知字段")
	}
	if _, ok := domainInt(input["expectedRevision"], 1, 9007199254740991); !ok {
		return bad("expectedRevision 必须是正整数")
	}
	_, hasText := input["text"]
	_, hasAvatar := input["avatar"]
	_, hasHeader := input["header"]
	if !hasText && !hasAvatar && !hasHeader {
		return bad("未提供任何资料变更")
	}
	if hasText && input["text"] != nil {
		textMap, ok := input["text"].(map[string]any)
		if !ok || len(textMap) > 64 {
			return bad("text 必须是对象且记录不超过 64 项")
		}
		for key, value := range textMap {
			if !domainTextKeys[key] && (len(key) > 100 || !domainRecordKeyPattern.MatchString(key)) {
				return bad("text 记录键非法")
			}
			if value != nil {
				s, ok := value.(string)
				if !ok || len(s) > 2048 {
					return bad("text 记录值非法")
				}
			}
		}
	}
	for _, key := range []string{"avatar", "header"} {
		v, present := input[key]
		if !present || v == nil {
			continue
		}
		media, ok := v.(map[string]any)
		if !ok || len(media) != 1 {
			return bad("媒体引用非法")
		}
		seedRaw, ok := media["seedHashHex"].(string)
		if !ok || !domainHex64Pattern.MatchString(seedRaw) {
			return bad("媒体引用非法")
		}
	}
	return nil
}

// ClassifyDomainIntent 与钱包 TS 同表三分类：known / unknown / invalid。
// trustedServiceOrigins 为已确认归属的服务 origin 列表；业务合法但归属未确认时降为 unknown（只转人工）。
func ClassifyDomainIntent(contentType string, content []byte, network string, trustedServiceOrigins []string) DomainClassification {
	business := classifyDomainBusiness(contentType, content, network)
	if business.Kind != "known" {
		return business
	}
	// 服务字段已在业务分类中通过 origin 格式校验；此处仅核对归属列表。
	service := domainIntentService(content)
	trusted := false
	for _, origin := range trustedServiceOrigins {
		if origin == service {
			trusted = true
			break
		}
	}
	if !trusted {
		return DomainClassification{Kind: "unknown", Action: business.Action, Explanation: business.Explanation, Service: service}
	}
	return business
}

func domainIntentService(content []byte) string {
	value, err := decodeStrictJSON(content)
	if err != nil {
		return ""
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	service, _ := obj["service"].(string)
	return service
}

func classifyDomainBusiness(contentType string, content []byte, network string) DomainClassification {
	if contentType != DomainIntentContentType {
		return DomainClassification{Kind: "unknown"}
	}
	value, err := decodeStrictJSON(content)
	if err != nil {
		return DomainClassification{Kind: "invalid", Reason: "域名意图 JSON 非法"}
	}
	obj, ok := value.(map[string]any)
	if !ok || !domainExactKeys(obj, []string{"requestId", "service", "method", "path", "input"}) {
		return DomainClassification{Kind: "invalid", Reason: "域名意图字段非法"}
	}
	requestID, _ := obj["requestId"].(string)
	service, _ := obj["service"].(string)
	method, _ := obj["method"].(string)
	path, _ := obj["path"].(string)
	input, _ := obj["input"].(map[string]any)
	if !domainRequestIDPattern.MatchString(requestID) || service == "" || method == "" || path == "" || input == nil {
		return DomainClassification{Kind: "invalid", Reason: "域名意图字段非法"}
	}
	if !domainServiceOriginValid(service) {
		return DomainClassification{Kind: "invalid", Reason: "目标服务地址非法"}
	}
	invalid := func(reason string) DomainClassification { return DomainClassification{Kind: "invalid", Reason: reason} }
	namePath := regexp.MustCompile(`^/v1/names/([^/]+)/(records|listing|transfer)$`).FindStringSubmatch(path)
	if namePath != nil {
		label, labelOK := domainLabel(namePath[1])
		if !labelOK {
			return invalid("域名标签非法")
		}
		switch {
		case method == "PATCH" && namePath[2] == "records":
			if problem := domainValidateRecords(input); problem != nil {
				return *problem
			}
			rev, _ := domainInt(input["expectedRevision"], 1, 9007199254740991)
			return DomainClassification{Kind: "known", Action: "修改公开资料", Explanation: fmt.Sprintf("更新域名 %s 的公开资料（expectedRevision=%d）。", label, rev)}
		case method == "PUT" && namePath[2] == "listing":
			if !domainExactKeys(input, []string{"expectedRevision", "priceSats", "payoutAddress"}) {
				return invalid("挂牌字段不完整或含未知字段")
			}
			if _, ok := domainInt(input["expectedRevision"], 1, 9007199254740991); !ok {
				return invalid("expectedRevision 必须是正整数")
			}
			price, ok := domainInt(input["priceSats"], 1, 9007199254740991)
			if !ok {
				return invalid("挂牌价格必须是正整数聪")
			}
			if !domainP2PKHAddress(input["payoutAddress"], network) {
				return invalid("收款地址不是当前网络的有效 P2PKH 地址")
			}
			return DomainClassification{Kind: "known", Action: "挂牌出售", Explanation: fmt.Sprintf("挂牌出售域名 %s，价格 %d 聪，收款地址 %s。付款核验后才会转让。", label, price, input["payoutAddress"].(string))}
		case method == "DELETE" && namePath[2] == "listing":
			id, ok := input["listingId"].(string)
			if !domainExactKeys(input, []string{"listingId"}) || !ok || !domainHex32Pattern.MatchString(id) {
				return invalid("listingId 非法")
			}
			return DomainClassification{Kind: "known", Action: "撤下挂牌", Explanation: fmt.Sprintf("撤下域名 %s 的挂牌（listingId=%s）。", label, id)}
		case method == "POST" && namePath[2] == "transfer":
			if !domainExactKeys(input, []string{"expectedRevision", "newOwnerPublicKeyHex"}) {
				return invalid("转让字段不完整或含未知字段")
			}
			if _, ok := domainInt(input["expectedRevision"], 1, 9007199254740991); !ok {
				return invalid("expectedRevision 必须是正整数")
			}
			newOwner, _ := input["newOwnerPublicKeyHex"].(string)
			if !domainPubkeyValid(input["newOwnerPublicKeyHex"]) {
				return invalid("新所有者公钥非法")
			}
			return DomainClassification{Kind: "known", Action: "转让域名", Explanation: fmt.Sprintf("将域名 %s 转让给 %s，转让后你将失去该域名的所有权。", label, newOwner)}
		}
		return DomainClassification{Kind: "unknown"}
	}
	if method == "POST" && path == "/v1/renewal-orders" {
		if !domainExactKeys(input, []string{"name", "years", "expectedRevision"}) {
			return invalid("续费订单字段不完整或含未知字段")
		}
		label, ok := domainLabel(input["name"])
		if !ok {
			return invalid("域名标签非法")
		}
		years, ok := domainInt(input["years"], 1, 100)
		if !ok {
			return invalid("续费年数必须在 1 到 100 之间")
		}
		if _, ok := domainInt(input["expectedRevision"], 1, 9007199254740991); !ok {
			return invalid("expectedRevision 必须是正整数")
		}
		return DomainClassification{Kind: "known", Action: "创建续费订单", Explanation: fmt.Sprintf("为域名 %s 创建 %d 年续费订单。此指令本身不付款。", label, years)}
	}
	if method == "POST" && path == "/v1/sale-orders" {
		if !domainExactKeys(input, []string{"name", "listingId"}) {
			return invalid("购买订单字段不完整或含未知字段")
		}
		label, ok := domainLabel(input["name"])
		if !ok {
			return invalid("域名标签非法")
		}
		id, ok := input["listingId"].(string)
		if !ok || !domainHex32Pattern.MatchString(id) {
			return invalid("listingId 非法")
		}
		return DomainClassification{Kind: "known", Action: "创建二手购买订单", Explanation: fmt.Sprintf("为挂牌域名 %s（listingId=%s）创建购买订单。此指令本身不付款。", label, id)}
	}
	if method == "POST" {
		if m := regexp.MustCompile(`^/v1/orders/([^/]+)/payment$`).FindStringSubmatch(path); m != nil {
			if !domainHex32Pattern.MatchString(m[1]) {
				return invalid("订单 ID 非法")
			}
			txid, ok := input["txid"].(string)
			if !domainExactKeys(input, []string{"txid"}) || !ok || !domainHex64Pattern.MatchString(txid) {
				return invalid("txid 非法")
			}
			return DomainClassification{Kind: "known", Action: "提交订单付款核验", Explanation: fmt.Sprintf("向订单 %s 提交付款交易 %s 以核验交割。此指令本身不发起付款。", m[1], txid)}
		}
	}
	return DomainClassification{Kind: "unknown"}
}
