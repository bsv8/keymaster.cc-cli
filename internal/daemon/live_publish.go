package daemon

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/StreamSeed/node"
	"github.com/bsv8/StreamSeed/protocol"
	"github.com/bsv8/keymaster.cc-cli/internal/mapv1"
	"github.com/bsv8/keymaster.cc-cli/internal/streamseed"
	"github.com/bsv8/keymaster.cc-cli/internal/wallet"
)

type livePublication struct {
	input    *io.PipeWriter
	cancel   context.CancelFunc
	done     chan struct{}
	streamID string
	author   string
	appendMu sync.Mutex
	result   kmapi.LivePublishFinishResult
	err      error
}

func (d *Daemon) livePublishBegin(ctx context.Context, raw json.RawMessage, attachments map[string][]byte) (any, map[string][]byte, *kmapi.ErrorDetail) {
	var request kmapi.LivePublishBeginRequest
	if err := decodeStrict(raw, &request); err != nil {
		return nil, nil, errDetail(kmapi.ErrBadRequest, "直播参数无效")
	}
	if problem := d.needUnlocked(); problem != nil {
		return nil, nil, problem
	}
	result, err := d.beginLivePublication(ctx, request, attachments["cover"])
	if err != nil {
		return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
	}
	return result, nil, nil
}

func (d *Daemon) beginLivePublication(ctx context.Context, request kmapi.LivePublishBeginRequest, cover []byte) (kmapi.LivePublishBeginResult, error) {
	var result kmapi.LivePublishBeginResult
	if request.Title == "" || request.MaxPublicationFeeSatoshis == 0 ||
		len(cover) == 0 || len(cover) > protocol.MaxCoverBytes {
		return result, fmt.Errorf("直播参数、封面或发布费上限无效")
	}
	aunel, err := streamseed.NewAunel(request.AunelOrigin)
	if err != nil {
		return result, err
	}
	info, _, err := d.store.Snapshot()
	if err != nil {
		return result, err
	}
	if request.Network != info.BsvNetwork {
		return result, fmt.Errorf("直播网络与当前钱包网络不符")
	}
	var root *rootHandle
	for _, item := range d.roots.list() {
		if item.deleted || item.catalog == nil || item.pricing == nil {
			continue
		}
		if root != nil {
			return result, fmt.Errorf("直播发布需要一个独立的售卖根目录")
		}
		root = &item
	}
	if root == nil {
		return result, fmt.Errorf("直播发布需要配置可售目录")
	}

	d.mu.Lock()
	if d.state != StateUnlocked || d.fundingWallet == nil {
		d.mu.Unlock()
		return result, fmt.Errorf("钱包已锁定")
	}
	author := d.publicKey
	privateKey := append([]byte(nil), d.privateKey...)
	funding := d.fundingWallet
	d.mu.Unlock()
	defer clearBytes(privateKey)

	publicKey, err := hex.DecodeString(author)
	if err != nil {
		return result, err
	}
	channelKey, err := protocol.NewChannelPublicKey(publicKey)
	if err != nil {
		return result, err
	}
	if err := aunel.Login(ctx, privateKey, publicKey, request.Network); err != nil {
		return result, err
	}
	publisher, err := streamseed.NewPublisher(root.root.Path, request.Title, request.Description, http.DetectContentType(cover), cover, channelKey)
	if err != nil {
		return result, err
	}
	sessionID, digest, err := aunel.Register(ctx, publisher)
	if err != nil {
		return result, err
	}
	lockingScript, err := aunel.PublicationScript(author, digest)
	if err != nil {
		return result, err
	}
	prepared, err := funding.PrepareUnsigned(ctx, []wallet.Output{{LockingScript: lockingScript}}, 0)
	if err != nil {
		return result, err
	}
	if prepared.Fee > request.MaxPublicationFeeSatoshis {
		return result, errors.Join(fmt.Errorf("直播发布费 %d 超过上限 %d 聪", prepared.Fee, request.MaxPublicationFeeSatoshis), funding.ReleasePrepared(prepared))
	}
	// MAP v1：费用核对后按完整未签交易模板签名，插入签名后再签交易输入。
	templateTx := mapv1.TemplateFromTransaction(prepared.Transaction, nil)
	templateBytes, err := mapv1.BuildTemplate(templateTx)
	if err != nil {
		return result, errors.Join(err, funding.ReleasePrepared(prepared))
	}
	digestSum, err := mapv1.Digest(templateBytes, request.Network)
	if err != nil {
		return result, errors.Join(err, funding.ReleasePrepared(prepared))
	}
	signatureHex, err := mapv1.SignDigest(privateKey, digestSum)
	if err != nil {
		return result, errors.Join(err, funding.ReleasePrepared(prepared))
	}
	signedScriptBytes, err := mapv1.BuildScript(mapv1.PublicationData{Type: "post", Format: "application/cbor", Content: digest}, author, signatureHex)
	if err != nil {
		return result, errors.Join(err, funding.ReleasePrepared(prepared))
	}
	signedTemplateTx := templateTx
	signedTemplateTx.Outputs = append([]mapv1.TemplateOutput(nil), templateTx.Outputs...)
	signedTemplateTx.Outputs[0].Script = signedScriptBytes
	if !mapv1.Verify(signedTemplateTx, request.Network) {
		return result, errors.Join(fmt.Errorf("MAP 签名验证失败"), funding.ReleasePrepared(prepared))
	}
	spend, err := funding.SignPrepared(prepared, func(tx *transaction.Transaction) error {
		if len(tx.Outputs) == 0 {
			return fmt.Errorf("MAP 输出缺失")
		}
		tx.Outputs[0].LockingScript = script.NewFromBytes(signedScriptBytes)
		return nil
	})
	if err != nil {
		return result, errors.Join(err, funding.ReleasePrepared(prepared))
	}
	if err := verifyFinalMapPayment(spend, signedTemplateTx, request.Network); err != nil {
		return result, errors.Join(err, funding.ReleasePrepared(prepared))
	}
	txid, err := funding.BroadcastPrepared(ctx, "live-publication", spend)
	if err != nil {
		return result, err
	}
	watchURL, err := aunel.WatchURL(request.Network, txid)
	if err != nil {
		return result, err
	}

	d.startMu.Lock()
	lifecycle := d.lifecycleCtx
	d.startMu.Unlock()
	if lifecycle == nil {
		return result, fmt.Errorf("直播交易 %s 已广播，后台尚未运行", txid)
	}
	liveCtx, cancel := context.WithCancel(lifecycle)
	reader, writer := io.Pipe()
	streamID := publisher.Program.StreamID().Hex()
	live := &livePublication{input: writer, cancel: cancel, done: make(chan struct{}), streamID: streamID, author: author}
	d.livePublications.Store(streamID, live)
	d.roots.retain(root.root.ID)
	go func() {
		defer close(live.done)
		defer d.roots.release(root.root.ID)
		defer cancel()
		closeOnCancel := context.AfterFunc(liveCtx, func() { _ = reader.CloseWithError(liveCtx.Err()) })
		defer closeOnCancel()
		defer reader.Close()

		end, err := publisher.IngestLive(liveCtx, reader, func() error {
			if _, err := root.catalog.Refresh(liveCtx, false); err != nil {
				return err
			}
			return aunel.Start(liveCtx, sessionID)
		})
		if err == nil {
			live.result, err = finishLivePublication(liveCtx, root, aunel, sessionID, streamID, end)
		}
		live.err = err
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("StreamSeed 发布 %s: %v", streamID, err)
		}
	}()
	return kmapi.LivePublishBeginResult{SessionID: streamID, StreamID: streamID, WatchURL: watchURL}, nil
}

func finishLivePublication(ctx context.Context, root *rootHandle, aunel *streamseed.Aunel, sessionID, streamID string, end node.BuiltNode) (kmapi.LivePublishFinishResult, error) {
	if _, err := root.catalog.Refresh(ctx, false); err != nil {
		return kmapi.LivePublishFinishResult{}, err
	}
	_, state, err := root.catalog.Program(ctx, streamID)
	endID := uint64(end.Document().NodeID)
	endSeed := end.SeedHash().Hex()
	if err != nil {
		return kmapi.LivePublishFinishResult{}, err
	}
	if state == nil || !state.HasEnd || !state.Contiguous || state.EndNodeID != endID || state.EndNodeSeed != endSeed {
		return kmapi.LivePublishFinishResult{}, fmt.Errorf("StreamSeed 归档仍未完整可售")
	}
	result := kmapi.LivePublishFinishResult{StreamID: streamID, EndNodeID: strconv.FormatUint(endID, 10), EndNodeSeedHash: endSeed}
	return result, aunel.End(ctx, sessionID, result.EndNodeID, result.EndNodeSeedHash)
}

func (d *Daemon) livePublishCommand(method string) apiHandler {
	return func(ctx context.Context, raw json.RawMessage, attachments map[string][]byte) (any, map[string][]byte, *kmapi.ErrorDetail) {
		var request kmapi.LivePublishSessionRequest
		if err := decodeStrict(raw, &request); err != nil || request.SessionID == "" {
			return nil, nil, errDetail(kmapi.ErrBadRequest, "直播会话参数无效")
		}
		if problem := d.needUnlocked(); problem != nil {
			return nil, nil, problem
		}
		active, found := d.livePublications.Load(request.SessionID)
		if !found {
			return nil, nil, errDetail(kmapi.ErrBadRequest, "直播会话不存在")
		}
		live := active.(*livePublication)
		d.mu.Lock()
		sameAuthor := d.state == StateUnlocked && d.publicKey == live.author
		d.mu.Unlock()
		if !sameAuthor {
			return nil, nil, errDetail(kmapi.ErrBadRequest, "直播会话不属于当前钱包")
		}
		switch method {
		case kmapi.MethodLivePublishAppend:
			part := attachments["media"]
			if len(part) == 0 || len(part) > 256*1024 {
				return nil, nil, errDetail(kmapi.ErrBadRequest, "媒体输入必须为 1 至 262144 字节")
			}
			live.appendMu.Lock()
			defer live.appendMu.Unlock()
			stop := context.AfterFunc(ctx, live.cancel)
			defer stop()
			if _, err := live.input.Write(part); err != nil {
				return nil, nil, errDetail(kmapi.ErrInternal, err.Error())
			}
			return kmapi.Ok{Ok: true}, nil, nil
		case kmapi.MethodLivePublishFinish:
			_ = live.input.Close()
			select {
			case <-ctx.Done():
				return nil, nil, errDetail(kmapi.ErrInternal, ctx.Err().Error())
			case <-live.done:
			}
			d.livePublications.Delete(request.SessionID)
			if live.err != nil {
				return nil, nil, errDetail(kmapi.ErrInternal, live.err.Error())
			}
			return live.result, nil, nil
		case kmapi.MethodLivePublishAbort:
			d.livePublications.Delete(request.SessionID)
			live.cancel()
			_ = live.input.CloseWithError(context.Canceled)
			return kmapi.Ok{Ok: true}, nil, nil
		}
		return nil, nil, errDetail(kmapi.ErrBadRequest, "未知直播操作")
	}
}
