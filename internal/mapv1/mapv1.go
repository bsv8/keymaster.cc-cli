// Package mapv1 实现 MAP 发布签名 v1（Keymaster 自有布局）的构造、解析、
// 交易模板摘要、签名与验签。规范与 TS 侧 KeymasterConnect signing 保持一致。
package mapv1

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/bsv-blockchain/go-sdk/transaction"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

const Prefix = "1PuQa7K62MiKCtssSLKy1kh56WWU7MtUR5"
const PlaceholderSignature = "00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"

var (
	hash64Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	pubkeyPattern = regexp.MustCompile(`^(02|03)[0-9a-f]{64}$`)
	sigPattern    = regexp.MustCompile(`^[0-9a-f]{128}$`)
)

var curveOrder, _ = new(big.Int).SetString("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141", 16)

type PublicationData struct {
	Type    string
	Format  string
	Content string
	Father  string
}

func (d PublicationData) Validate() error {
	if !hash64Pattern.MatchString(d.Content) {
		return fmt.Errorf("MAP content 必须是 64 位小写十六进制摘要")
	}
	switch d.Type {
	case "post":
		if d.Father != "" {
			return fmt.Errorf("MAP post 不得携带 father")
		}
		if d.Format != "application/cbor" && d.Format != "text/plain" && d.Format != "text/markdown" && d.Format != "application/json" {
			return fmt.Errorf("MAP format 不支持")
		}
	case "reply":
		if d.Format != "text/plain" && d.Format != "text/markdown" && d.Format != "application/json" {
			return fmt.Errorf("MAP reply format 不支持")
		}
		if !hash64Pattern.MatchString(d.Father) {
			return fmt.Errorf("MAP father 必须是 64 位小写十六进制交易 ID")
		}
	default:
		return fmt.Errorf("MAP type 不支持")
	}
	return nil
}

func pushBytes(value string) []byte {
	b := []byte(value)
	if len(b) <= 75 {
		return append([]byte{byte(len(b))}, b...)
	}
	return append([]byte{0x4c, byte(len(b))}, b...)
}

// BuildScript 按 v1 布局构造完整脚本字节（签名值由钱包批准后填入）。
func BuildScript(data PublicationData, authorPublicKeyHex, signatureHex string) ([]byte, error) {
	if err := data.Validate(); err != nil {
		return nil, err
	}
	if !pubkeyPattern.MatchString(authorPublicKeyHex) {
		return nil, fmt.Errorf("MAP author 公钥非法")
	}
	if !sigPattern.MatchString(signatureHex) {
		return nil, fmt.Errorf("MAP 签名编码非法")
	}
	fields := []string{Prefix, "SET", "app", "keymaster", "version", "1", "author", strings.ToLower(authorPublicKeyHex), "type", data.Type, "format", data.Format, "content", data.Content}
	if data.Type == "reply" {
		fields = append(fields, "father", data.Father)
	}
	fields = append(fields, "signature", strings.ToLower(signatureHex))
	out := []byte{0, 0x6a}
	for _, f := range fields {
		out = append(out, pushBytes(f)...)
	}
	return out, nil
}

type Parsed struct {
	Data       PublicationData
	Author     string
	SignatureHex string
}

// ParseScript 严格解析：最短 push、UTF-8、字段顺序与重编码一致。
func ParseScript(script []byte) (Parsed, bool) {
	if len(script) < 2 || script[0] != 0 || script[1] != 0x6a {
		return Parsed{}, false
	}
	body := script[2:]
	var fields []string
	for len(body) > 0 {
		opcode := body[0]
		body = body[1:]
		var n int
		if opcode <= 75 {
			n = int(opcode)
		} else if opcode == 0x4c {
			if len(body) < 1 {
				return Parsed{}, false
			}
			n = int(body[0])
			body = body[1:]
			if n <= 75 {
				return Parsed{}, false
			}
		} else {
			return Parsed{}, false
		}
		if n == 0 || n > len(body) || !utf8.Valid(body[:n]) {
			return Parsed{}, false
		}
		fields = append(fields, string(body[:n]))
		body = body[n:]
	}
	if len(fields) != 16 && len(fields) != 18 {
		return Parsed{}, false
	}
	if fields[0] != Prefix || fields[1] != "SET" || fields[2] != "app" || fields[3] != "keymaster" || fields[4] != "version" || fields[5] != "1" ||
		fields[6] != "author" || fields[8] != "type" || fields[10] != "format" || fields[12] != "content" {
		return Parsed{}, false
	}
	data := PublicationData{Type: fields[9], Format: fields[11], Content: fields[13]}
	cursor := 14
	if data.Type == "reply" {
		if len(fields) != 18 || fields[14] != "father" {
			return Parsed{}, false
		}
		data.Father = fields[15]
		cursor = 16
	} else if data.Type != "post" || len(fields) != 16 {
		return Parsed{}, false
	}
	if fields[cursor] != "signature" || cursor+1 != len(fields)-1 {
		return Parsed{}, false
	}
	author := fields[7]
	sig := fields[cursor+1]
	if !pubkeyPattern.MatchString(author) || !sigPattern.MatchString(sig) || data.Validate() != nil {
		return Parsed{}, false
	}
	rebuilt, err := BuildScript(data, author, sig)
	if err != nil || !bytes.Equal(rebuilt, script) {
		return Parsed{}, false
	}
	return Parsed{Data: data, Author: author, SignatureHex: sig}, true
}

type TemplateInput struct {
	TxidHexDisplay string
	Vout           uint32
	Sequence       uint32
}

type TemplateOutput struct {
	Amount uint64
	Script []byte
}

type TemplateTx struct {
	Version  uint32
	Inputs   []TemplateInput
	Outputs  []TemplateOutput
	LockTime uint32
}

// TemplateFromTransaction 从 go-sdk 交易提取模板字段；placeholder 非空时替换输出 0 脚本。
func TemplateFromTransaction(tx *transaction.Transaction, placeholderScript []byte) TemplateTx {
	out := TemplateTx{Version: tx.Version, LockTime: tx.LockTime}
	for _, in := range tx.Inputs {
		out.Inputs = append(out.Inputs, TemplateInput{TxidHexDisplay: in.SourceTXID.String(), Vout: in.SourceTxOutIndex, Sequence: in.SequenceNumber})
	}
	for i, o := range tx.Outputs {
		s := []byte(*o.LockingScript)
		if i == 0 && placeholderScript != nil {
			s = placeholderScript
		}
		out.Outputs = append(out.Outputs, TemplateOutput{Amount: o.Satoshis, Script: s})
	}
	return out
}

func compactSize(value uint64) []byte {
	switch {
	case value < 253:
		return []byte{byte(value)}
	case value <= 0xffff:
		b := make([]byte, 3)
		b[0] = 0xfd
		binary.LittleEndian.PutUint16(b[1:], uint16(value))
		return b
	case value <= 0xffffffff:
		b := make([]byte, 5)
		b[0] = 0xfe
		binary.LittleEndian.PutUint32(b[1:], uint32(value))
		return b
	default:
		b := make([]byte, 9)
		b[0] = 0xff
		binary.LittleEndian.PutUint64(b[1:], value)
		return b
	}
}

// BuildTemplate 按 v1 模板规则序列化：输入解锁脚本为空（单字节 00）。
func BuildTemplate(tx TemplateTx) ([]byte, error) {
	if len(tx.Inputs) == 0 {
		return nil, fmt.Errorf("MAP 模板至少需要一个输入")
	}
	var buf bytes.Buffer
	writeU32 := func(v uint32) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], v)
		buf.Write(b[:])
	}
	writeU32(tx.Version)
	buf.Write(compactSize(uint64(len(tx.Inputs))))
	for _, in := range tx.Inputs {
		display, err := hex.DecodeString(in.TxidHexDisplay)
		if err != nil || len(display) != 32 {
			return nil, fmt.Errorf("MAP 模板前序 txid 非法")
		}
		for i := 31; i >= 0; i-- {
			buf.WriteByte(display[i])
		}
		writeU32(in.Vout)
		buf.WriteByte(0)
		writeU32(in.Sequence)
	}
	buf.Write(compactSize(uint64(len(tx.Outputs))))
	for _, o := range tx.Outputs {
		var amount [8]byte
		binary.LittleEndian.PutUint64(amount[:], o.Amount)
		buf.Write(amount[:])
		buf.Write(compactSize(uint64(len(o.Script))))
		buf.Write(o.Script)
	}
	writeU32(tx.LockTime)
	return buf.Bytes(), nil
}

// Digest 计算域隔离摘要 SHA256(tag || tag || networkByte || T)。
func Digest(template []byte, network string) ([32]byte, error) {
	var networkByte byte
	switch network {
	case "main":
		networkByte = 0
	case "test":
		networkByte = 1
	default:
		return [32]byte{}, fmt.Errorf("MAP 网络非法")
	}
	tag := sha256.Sum256([]byte("keymaster.map.publication.v1"))
	h := sha256.New()
	h.Write(tag[:])
	h.Write(tag[:])
	h.Write([]byte{networkByte})
	h.Write(template)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

// SignDigest 对 32 字节摘要直接做 ECDSA（low-S），返回 128 位小写十六进制签名。
func SignDigest(privateKey []byte, digest [32]byte) (string, error) {
	if len(privateKey) != 32 {
		return "", fmt.Errorf("私钥非法")
	}
	priv := secp.PrivKeyFromBytes(privateKey)
	sig := ecdsa.Sign(priv, digest[:])
	rScalar := sig.R()
	sScalar := sig.S()
	rBytes := rScalar.Bytes()
	sBytesArr := sScalar.Bytes()
	sInt := new(big.Int).SetBytes(sBytesArr[:])
	if sInt.Cmp(new(big.Int).Rsh(curveOrder, 1)) > 0 {
		sInt.Sub(curveOrder, sInt)
	}
	sBytes := make([]byte, 32)
	sb := sInt.Bytes()
	copy(sBytes[32-len(sb):], sb)
	rb := make([]byte, 32)
	copy(rb, rBytes[:])
	return hex.EncodeToString(append(rb, sBytes...)), nil
}

// Verify 完整验签：严格解析、恢复占位模板、摘要与作者公钥 low-S 验签；只允许可选标准 P2PKH 找零形状。
func Verify(tx TemplateTx, network string) bool {
	if len(tx.Outputs) == 0 || len(tx.Outputs) > 2 || tx.Outputs[0].Amount != 0 {
		return false
	}
	if len(tx.Outputs) == 2 {
		change := tx.Outputs[1]
		s := change.Script
		isP2pkh := len(s) == 25 && s[0] == 0x76 && s[1] == 0xa9 && s[2] == 0x14 && s[23] == 0x88 && s[24] == 0xac
		if !isP2pkh || change.Amount == 0 {
			return false
		}
	}
	parsed, ok := ParseScript(tx.Outputs[0].Script)
	if !ok || parsed.SignatureHex == PlaceholderSignature {
		return false
	}
	signature, err := hex.DecodeString(parsed.SignatureHex)
	if err != nil || len(signature) != 64 {
		return false
	}
	sInt := new(big.Int).SetBytes(signature[32:])
	if sInt.Sign() <= 0 || sInt.Cmp(new(big.Int).Rsh(curveOrder, 1)) > 0 {
		return false
	}
	placeholder, err := BuildScript(parsed.Data, parsed.Author, PlaceholderSignature)
	if err != nil {
		return false
	}
	templateTx := tx
	templateTx.Outputs = append([]TemplateOutput(nil), tx.Outputs...)
	templateTx.Outputs[0].Script = placeholder
	templateBytes, err := BuildTemplate(templateTx)
	if err != nil {
		return false
	}
	digest, err := Digest(templateBytes, network)
	if err != nil {
		return false
	}
	keyBytes, err := hex.DecodeString(parsed.Author)
	if err != nil {
		return false
	}
	pub, err := secp.ParsePubKey(keyBytes)
	if err != nil {
		return false
	}
	var r, s secp.ModNScalar
	if r.SetByteSlice(signature[:32]) || s.SetByteSlice(signature[32:]) || r.IsZero() || s.IsZero() {
		return false
	}
	return ecdsa.NewSignature(&r, &s).Verify(digest[:], pub)
}
