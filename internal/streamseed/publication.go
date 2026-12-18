package streamseed

import (
	"fmt"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv8/keymaster.cc-cli/internal/mapv1"
)

// PublicationScript 构造 MAP v1 节目单占位脚本（签名值为协议占位）。
// 钱包须在冻结完整交易计划后按 MAP v1 模板签名并替换签名值，再签交易输入。
func (a *Aunel) PublicationScript(author, digest string) (*script.Script, error) {
	data := mapv1.PublicationData{Type: "post", Format: "application/cbor", Content: digest}
	if err := data.Validate(); err != nil {
		return nil, fmt.Errorf("节目单摘要无效")
	}
	scriptBytes, err := mapv1.BuildScript(data, author, mapv1.PlaceholderSignature)
	if err != nil {
		return nil, err
	}
	return script.NewFromBytes(scriptBytes), nil
}
