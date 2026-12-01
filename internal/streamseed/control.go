// Package streamseed 封装 StreamSeed 控制流、签名端口和宿主侧请求绑定。
// 它不替代 SDK 的 CBOR/签名验证，也不接触普通 BitFS Artifact 流。
package streamseed

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	bitfsprotocol "github.com/bsv8/BitFSProtocol/protocol"
	channels "github.com/bsv8/ChannelProtocol"
	"github.com/bsv8/StreamSeed/control"
	streamprotocol "github.com/bsv8/StreamSeed/protocol"
)

const (
	// ProtocolID 是 StreamSeed 控制消息的独立 libp2p/WebRTC stream。
	ProtocolID = control.ProtocolID
	// MaxFrameBytes 与 SDK 的 exact CBOR 上限一致。
	MaxFrameBytes = control.MaxMessageBytes
)

// DigestSigner 把现有 BitFS 32 字节摘要签名器适配为 StreamSeed control.Signer。
// 私钥和签名 preimage 不进入该适配器，也不进入日志。
type DigestSigner struct {
	signer bitfsprotocol.Signer
	key    streamprotocol.ChannelPublicKey
}

var _ control.Signer = (*DigestSigner)(nil)

func NewDigestSigner(signer bitfsprotocol.Signer) (*DigestSigner, error) {
	if signer == nil {
		return nil, errors.New("streamseed: signer is required")
	}
	key, err := streamprotocol.NewChannelPublicKey(signer.PublicKey().Bytes())
	if err != nil {
		return nil, fmt.Errorf("streamseed: signer public key: %w", err)
	}
	return &DigestSigner{signer: signer, key: key}, nil
}

func (s *DigestSigner) PublicKey() streamprotocol.ChannelPublicKey { return s.key }

func (s *DigestSigner) SignDigest(ctx context.Context, digest []byte) ([]byte, error) {
	if s == nil || s.signer == nil {
		return nil, errors.New("streamseed: signer is not initialized")
	}
	value, err := bitfsprotocol.NewDigest32(digest)
	if err != nil {
		return nil, err
	}
	return s.signer.Sign(ctx, bitfsprotocol.SigningRequest{
		Purpose: bitfsprotocol.PurposeWireMessage,
		Digest:  value,
	})
}

// DemandBinding 是已验签 Channel HashRequest 的控制协议绑定值。
type DemandBinding struct {
	Buyer  streamprotocol.ChannelPublicKey
	ID     [32]byte
	Digest streamprotocol.Digest
}

func NewDemandBinding(messageID string, demandDigest []byte, buyerPublicKey []byte) (DemandBinding, error) {
	var binding DemandBinding
	id, err := channels.ParseMessageID(messageID)
	if err != nil {
		return binding, fmt.Errorf("streamseed: demand id: %w", err)
	}
	digest, err := streamprotocol.NewDigest(demandDigest)
	if err != nil {
		return binding, fmt.Errorf("streamseed: demand digest: %w", err)
	}
	buyer, err := streamprotocol.NewChannelPublicKey(buyerPublicKey)
	if err != nil {
		return binding, fmt.Errorf("streamseed: buyer public key: %w", err)
	}
	copy(binding.ID[:], id.Bytes())
	binding.Digest = digest
	binding.Buyer = buyer
	return binding, nil
}

// Quote 保存卖方已签署并自验的 ProgramQuote，以及后续 NodeRequest 绑定的
// SHA-256(exact ProgramQuote CBOR)。
type Quote struct {
	Message control.Message
	Digest  streamprotocol.Digest
}

func BuildProgramQuote(ctx context.Context, body control.ProgramQuoteBody, signer control.Signer) (Quote, error) {
	message, err := control.BuildProgramQuote(ctx, body, signer)
	if err != nil {
		return Quote{}, err
	}
	return Quote{Message: message, Digest: MessageDigest(message)}, nil
}

func MessageDigest(message control.Message) streamprotocol.Digest {
	return streamprotocol.Digest(sha256.Sum256(message.Bytes()))
}

// VerifyNodeRequest 先由 SDK 验证 exact CBOR、签名和已认证 remote key，再核对
// 报价、需求、双方身份、有效期、节目和节点身份。过期与价格/可售性由宿主处理。
func VerifyNodeRequest(data []byte, remoteKey streamprotocol.ChannelPublicKey, quote Quote, demand DemandBinding, now time.Time) (control.Message, error) {
	if !quote.Message.IsVerified() || quote.Message.Kind() != control.KindProgramQuote {
		return control.Message{}, &control.Error{Code: control.ErrorProgramUnverified, Err: errors.New("quote is not a verified ProgramQuote")}
	}
	if quote.Digest != MessageDigest(quote.Message) {
		return control.Message{}, &control.Error{Code: control.ErrorProgramUnverified, Err: errors.New("program quote digest does not match exact message")}
	}
	message, err := control.Verify(data, control.KindNodeRequest, remoteKey)
	if err != nil {
		return control.Message{}, err
	}
	quoteBody := quote.Message.Quote()
	request := message.Request()
	nowMS := uint64(now.UnixMilli())
	if quoteBody.ExpiresAtMS <= nowMS {
		return control.Message{}, &control.Error{Code: control.ErrorQuoteExpired, Err: errors.New("program quote expired")}
	}
	if request.ExpiresAtMS <= nowMS {
		return control.Message{}, &control.Error{Code: control.ErrorQuoteExpired, Err: errors.New("node request expired")}
	}
	if !remoteKey.Equal(demand.Buyer) || !request.BuyerPublicKey.Equal(demand.Buyer) || !quoteBody.BuyerPublicKey.Equal(demand.Buyer) {
		return control.Message{}, &control.Error{Code: control.ErrorIdentityMismatch, Err: errors.New("buyer identity differs from demand or connection")}
	}
	if !request.SellerPublicKey.Equal(quoteBody.SellerPublicKey) {
		return control.Message{}, &control.Error{Code: control.ErrorIdentityMismatch, Err: errors.New("seller identity differs from program quote")}
	}
	if request.ProgramSeedHash != quoteBody.ProgramSeedHash {
		return control.Message{}, &control.Error{Code: control.ErrorRequestBindingMismatch, Err: errors.New("program seed hash differs from quote")}
	}
	if request.DemandID != quoteBody.DemandID || request.DemandID != demand.ID {
		return control.Message{}, &control.Error{Code: control.ErrorRequestBindingMismatch, Err: errors.New("demand id differs from quote or verified demand")}
	}
	if quoteBody.DemandDigest != demand.Digest {
		return control.Message{}, &control.Error{Code: control.ErrorRequestBindingMismatch, Err: errors.New("quote demand digest differs from verified demand")}
	}
	if request.QuoteDigest != quote.Digest {
		return control.Message{}, &control.Error{Code: control.ErrorRequestBindingMismatch, Err: errors.New("program quote digest mismatch")}
	}
	return message, nil
}

// ReadFrame 读取 uvarint 长度 + exact CBOR；不缓存多余字节，因此可反复用于同一流。
func ReadFrame(reader io.Reader) ([]byte, error) {
	if reader == nil {
		return nil, &control.Error{Code: control.ErrorMalformedControl, Err: errors.New("nil reader")}
	}
	var encoded [binary.MaxVarintLen64]byte
	for index := 0; index < binary.MaxVarintLen64; index++ {
		var buffer [1]byte
		n, err := reader.Read(buffer[:])
		if n == 1 {
			encoded[index] = buffer[0]
			if buffer[0] < 0x80 || index == binary.MaxVarintLen64-1 {
				length, consumed := binary.Uvarint(encoded[:index+1])
				if consumed <= 0 {
					return nil, &control.Error{Code: control.ErrorMalformedControl, Err: errors.New("uvarint overflow")}
				}
				if length == 0 || length > MaxFrameBytes {
					return nil, &control.Error{Code: control.ErrorMalformedControl, Err: fmt.Errorf("frame length %d outside 1..%d", length, MaxFrameBytes)}
				}
				data := make([]byte, int(length))
				if _, err := io.ReadFull(reader, data); err != nil {
					return nil, &control.Error{Code: control.ErrorMalformedControl, Err: err}
				}
				return data, nil
			}
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) && index > 0 {
				return nil, &control.Error{Code: control.ErrorMalformedControl, Err: io.ErrUnexpectedEOF}
			}
			return nil, err
		}
		if n == 0 {
			return nil, &control.Error{Code: control.ErrorMalformedControl, Err: io.ErrNoProgress}
		}
	}
	return nil, &control.Error{Code: control.ErrorMalformedControl, Err: errors.New("uvarint length exceeds 10 bytes")}
}

// WriteFrame 写出一条完整控制帧。
func WriteFrame(writer io.Writer, data []byte) error {
	if writer == nil {
		return &control.Error{Code: control.ErrorMalformedControl, Err: errors.New("nil writer")}
	}
	if len(data) == 0 || len(data) > MaxFrameBytes {
		return &control.Error{Code: control.ErrorMalformedControl, Err: fmt.Errorf("frame length %d outside 1..%d", len(data), MaxFrameBytes)}
	}
	frame := binary.AppendUvarint(nil, uint64(len(data)))
	frame = append(frame, data...)
	for len(frame) > 0 {
		n, err := writer.Write(frame)
		if n > 0 {
			frame = frame[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func WriteMessage(writer io.Writer, message control.Message) error {
	if !message.IsVerified() {
		return &control.Error{Code: control.ErrorInvalidSignature, Err: errors.New("refusing to write unverified control message")}
	}
	return WriteFrame(writer, message.Bytes())
}

// RequestIDForError 只在 exact CBOR 可严格解码时提取关联 ID；签名失败仍可
// 安全地用它关联错误，但不能据此建立任何请求授权。
func RequestIDForError(data []byte) ([32]byte, bool) {
	message, err := control.Decode(data)
	if err != nil || message.Kind() != control.KindNodeRequest {
		return [32]byte{}, false
	}
	return message.Request().RequestID, true
}

func WriteControlError(ctx context.Context, writer io.Writer, buyer, seller streamprotocol.ChannelPublicKey, requestID [32]byte, code control.ErrorCode, signer control.Signer) error {
	message, err := control.BuildControlError(ctx, control.ControlErrorBody{
		BuyerPublicKey: buyer, SellerPublicKey: seller, RequestID: requestID, Code: code,
	}, signer)
	if err != nil {
		return err
	}
	return WriteMessage(writer, message)
}

// CodeOf 把 SDK/控制/framing 错误映射为线上稳定分类；未知主机错误只暴露 INTERNAL。
func CodeOf(err error) control.ErrorCode {
	if err == nil {
		return ""
	}
	if code := control.CodeOf(err); code != "" {
		if code == control.ErrorCancelled || code == control.ErrorSignerFailure {
			return control.ErrorInternal
		}
		return code
	}
	switch streamprotocol.CodeOf(err) {
	case streamprotocol.ErrorSeedHashMismatch, streamprotocol.ErrorStreamIDMismatch,
		streamprotocol.ErrorPublisherKeyMismatch, streamprotocol.ErrorInvalidVerifiedProgram,
		streamprotocol.ErrorSignatureMismatch:
		return control.ErrorProgramUnverified
	case streamprotocol.ErrorNodeIDMismatch, streamprotocol.ErrorInvalidNodeSequence,
		streamprotocol.ErrorInvalidReference:
		return control.ErrorNodeNotInProgram
	case streamprotocol.ErrorFieldTooLarge, streamprotocol.ErrorInvalidCBOR,
		streamprotocol.ErrorNonCanonicalCBOR, streamprotocol.ErrorInvalidLength,
		streamprotocol.ErrorTrailingData:
		return control.ErrorMalformedControl
	case streamprotocol.ErrorInvalidPublicKey, streamprotocol.ErrorInvalidSignature,
		streamprotocol.ErrorInvalidHashEncoding:
		return control.ErrorInvalidBody
	case streamprotocol.ErrorReadFailure:
		return control.ErrorContentUnavailable
	default:
		return control.ErrorInternal
	}
}
