package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv8/BitFSProtocol/content"
	bitfsdebug "github.com/bsv8/BitFSProtocol/debug"
	"github.com/bsv8/BitFSProtocol/protocol"
	channels "github.com/bsv8/ChannelProtocol"
	"github.com/bsv8/ChannelProtocol/hashrequest"
	"github.com/bsv8/ChannelProtocol/publicmessage"
	"github.com/bsv8/StreamSeed/control"
	streamprotocol "github.com/bsv8/StreamSeed/protocol"
	"github.com/bsv8/bitcoin-libp2p/webrtcinterconnect"
	"github.com/bsv8/keymaster.cc-bitfs/seller"
	"github.com/bsv8/keymaster.cc-bitfs/transport"
	"github.com/bsv8/keymaster.cc-cli/internal/catalog"
	"github.com/bsv8/keymaster.cc-cli/internal/discovery"
	websignal "github.com/bsv8/keymaster.cc-cli/internal/signal"
	streamseed "github.com/bsv8/keymaster.cc-cli/internal/streamseed"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pprotocol "github.com/libp2p/go-libp2p/core/protocol"
	ma "github.com/multiformats/go-multiaddr"
	msmux "github.com/multiformats/go-multistream"
)

const streamSeedQuoteTTL = 5 * time.Minute

type buyerConnection struct {
	conn  network.Conn
	close func()
}

func openStreamSeedBuyerConnection(ctx context.Context, demand discovery.Demand, signaling *websignal.Inbox, webrtcTransport *webrtcinterconnect.Transport, sellerHost host.Host) (*buyerConnection, error) {
	webrtc := false
	for _, candidate := range demand.Locators {
		if candidate.Kind == hashrequest.LocatorWebRTCSDP {
			webrtc = true
			break
		}
	}
	if webrtc {
		return openWebRTCBuyerConnection(ctx, demand, signaling, webrtcTransport, sellerHost)
	}
	locator := ""
	for _, candidate := range demand.Locators {
		if candidate.Kind == hashrequest.LocatorMultiaddr && candidate.Address != "" {
			locator = candidate.Address
			break
		}
	}
	if locator == "" {
		return nil, errors.New("streamseed: demand has no usable locator")
	}
	address, err := ma.NewMultiaddr(locator)
	if err != nil {
		return nil, fmt.Errorf("streamseed: invalid multiaddr: %w", err)
	}
	info, err := peer.AddrInfoFromP2pAddr(address)
	if err != nil {
		return nil, fmt.Errorf("streamseed: multiaddr needs /p2p/<peer id>: %w", err)
	}
	if err := sellerHost.Connect(ctx, *info); err != nil {
		return nil, fmt.Errorf("streamseed: connect buyer: %w", err)
	}
	connection := newestBuyerConnection(sellerHost, info.ID)
	if connection == nil {
		return nil, errors.New("streamseed: authenticated buyer connection is unavailable")
	}
	return &buyerConnection{conn: connection, close: func() {}}, nil
}

func openWebRTCBuyerConnection(ctx context.Context, demand discovery.Demand, signaling *websignal.Inbox, webrtcTransport *webrtcinterconnect.Transport, sellerHost host.Host) (*buyerConnection, error) {
	if signaling == nil || webrtcTransport == nil {
		return nil, errors.New("streamseed: WebRTC transport is not ready")
	}
	webrtcSessionID, err := websignal.NewSessionID()
	if err != nil {
		return nil, err
	}
	attemptID := webrtcSessionID
	closeSignaling := func() { signaling.CloseSession(webrtcSessionID) }
	requestMessageID, err := channels.ParseMessageID(demand.MessageID)
	if err != nil {
		return nil, err
	}
	buyerPublic, err := channels.ParsePublicKey(demand.FromPublicKey)
	if err != nil {
		return nil, err
	}
	if err := signaling.OpenSession(webrtcSessionID, attemptID, requestMessageID, buyerPublic); err != nil {
		return nil, err
	}
	buyerPeer, err := websignal.BuyerPeerID(demand.FromPublicKey)
	if err != nil {
		closeSignaling()
		return nil, err
	}
	peerID, err := peer.Decode(buyerPeer)
	if err != nil {
		closeSignaling()
		return nil, err
	}
	if err := webrtcTransport.QueueSessionIDs(webrtcSessionID, attemptID); err != nil {
		closeSignaling()
		return nil, err
	}
	address := webrtcinterconnect.BuildAddress(peerID)
	if err := sellerHost.Connect(ctx, peer.AddrInfo{ID: peerID, Addrs: []ma.Multiaddr{address}}); err != nil {
		closeSignaling()
		return nil, err
	}
	connection := newestBuyerConnection(sellerHost, peerID)
	if connection == nil {
		closeSignaling()
		return nil, errors.New("streamseed: WebRTC connection is unavailable")
	}
	return &buyerConnection{conn: connection, close: closeSignaling}, nil
}

func newestBuyerConnection(h host.Host, id peer.ID) network.Conn {
	connections := h.Network().ConnsToPeer(id)
	var newest network.Conn
	for _, connection := range connections {
		if newest == nil || connection.Stat().Opened.After(newest.Stat().Opened) {
			newest = connection
		}
	}
	return newest
}

// newStreamOnConnection 在指定已认证连接上协商协议，保证控制流和后续文件流
// 不会因 host 重新选路而落到另一条连接。
func newStreamOnConnection(ctx context.Context, connection network.Conn, protocolID libp2pprotocol.ID) (network.Stream, error) {
	if connection == nil {
		return nil, errors.New("streamseed: connection is required")
	}
	stream, err := connection.NewStream(ctx)
	if err != nil {
		return nil, err
	}
	type negotiationResult struct {
		selected libp2pprotocol.ID
		err      error
	}
	result := make(chan negotiationResult, 1)
	go func() {
		selected, err := msmux.SelectOneOf([]libp2pprotocol.ID{protocolID}, stream)
		result <- negotiationResult{selected: selected, err: err}
	}()
	var negotiated negotiationResult
	select {
	case negotiated = <-result:
	case <-ctx.Done():
		_ = stream.ResetWithError(network.StreamProtocolNegotiationFailed)
		<-result
		return nil, ctx.Err()
	}
	if negotiated.err != nil {
		_ = stream.ResetWithError(network.StreamProtocolNegotiationFailed)
		return nil, negotiated.err
	}
	if negotiated.selected != protocolID {
		_ = stream.ResetWithError(network.StreamProtocolNegotiationFailed)
		return nil, fmt.Errorf("streamseed: negotiated unexpected protocol %s", negotiated.selected)
	}
	if err := stream.SetProtocol(protocolID); err != nil {
		_ = stream.ResetWithError(network.StreamResourceLimitExceeded)
		return nil, err
	}
	return stream, nil
}

// fixedBlockPricing 保留节点自身的 seed 价格，但把 Kind 1 的完整块价格固定为
// 已签署 ProgramQuote 的价格，避免节目与节点定价文件不同造成价格分裂。
type fixedBlockPricing struct {
	base      seller.Pricing
	fullBlock uint64
}

func (p fixedBlockPricing) Effective(relativePath string) (string, string, bool) {
	seedPrice, _, override := p.base.Effective(relativePath)
	return seedPrice, strconv.FormatUint(p.fullBlock, 10), override
}

var (
	errNodeQuotePrice   = errors.New("streamseed: node Kind 1 block price mismatch")
	errNodeQuoteBinding = errors.New("streamseed: node Kind 1 binding mismatch")
)

func verifyStreamSeedNodeQuote(service *seller.Seller, buyer protocol.PublicKey, node *catalog.Node, raw []byte, fullBlockPrice uint64) error {
	signed, err := content.DecodeSignedFileQuote(raw)
	if err != nil {
		return err
	}
	terms, err := content.VerifyFileQuoteEvidence(signed)
	if err != nil {
		return err
	}
	if terms.FullBlockPriceSatoshis != fullBlockPrice {
		return errNodeQuotePrice
	}
	seedHash, err := hex.DecodeString(node.NodeSeedHash)
	if err != nil || !bytes.Equal(terms.SeedHash, seedHash) {
		return errNodeQuoteBinding
	}
	if !bytes.Equal(terms.BuyerPublicKey, buyer.Bytes()) || !bytes.Equal(signed.SellerPublicKey, service.Signer.PublicKey().Bytes()) {
		return errNodeQuoteBinding
	}
	return nil
}

func streamSeedErrorCode(err error) control.ErrorCode {
	switch {
	case errors.Is(err, catalog.ErrProgramNotFound):
		return control.ErrorProgramNotFound
	case errors.Is(err, catalog.ErrProgramUnverified):
		return control.ErrorProgramUnverified
	case errors.Is(err, catalog.ErrNodeNotFound):
		return control.ErrorNodeNotInProgram
	case errors.Is(err, catalog.ErrSequenceConflict):
		return control.ErrorSequenceConflict
	case errors.Is(err, catalog.ErrContentUnavailable):
		return control.ErrorContentUnavailable
	default:
		return streamseed.CodeOf(err)
	}
}

func serveStreamSeedDemand(ctx context.Context, roots *rootsManager, chosenCat *catalog.Catalog, demand discovery.Demand, program catalog.Program, state catalog.StreamState, service *seller.Seller, buyer protocol.PublicKey, signaling *websignal.Inbox, webrtcTransport *webrtcinterconnect.Transport, sellerHost host.Host, streamSeedNotice chan<- string) {
	roots.retain(service.RootID)
	defer roots.release(service.RootID)

	controlSigner, err := streamseed.NewDigestSigner(service.Signer)
	if err != nil {
		fmt.Fprintf(os.Stderr, "km: StreamSeed 签名器失败 %s: %v\n", demand.MessageID, err)
		return
	}
	buyerRaw := buyer.Bytes()
	demandBinding, err := streamseed.NewDemandBinding(demand.MessageID, demand.DemandDigest, buyerRaw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "km: StreamSeed 需求绑定失败 %s: %v\n", demand.MessageID, err)
		return
	}
	programHash, err := streamprotocol.ParseDigestHex(program.SeedHashHex)
	if err != nil {
		return
	}
	_, blockPrice, _ := service.Pricing.Effective(program.RelativePath)
	fullBlockPrice, err := strconv.ParseUint(blockPrice, 10, 64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "km: StreamSeed 节目块单价无效 %s: %v\n", demand.MessageID, err)
		return
	}
	now := time.Now()
	expiresAtMS := demand.ExpiresAt.UnixMilli()
	latest := now.Add(streamSeedQuoteTTL).UnixMilli()
	if expiresAtMS <= now.UnixMilli() {
		return
	}
	if expiresAtMS > latest {
		expiresAtMS = latest
	}
	quoteBody := control.ProgramQuoteBody{
		ProgramSeedHash:        programHash,
		BuyerPublicKey:         demandBinding.Buyer,
		SellerPublicKey:        controlSigner.PublicKey(),
		DemandID:               demandBinding.ID,
		DemandDigest:           demandBinding.Digest,
		ExpiresAtMS:            uint64(expiresAtMS),
		FullBlockPriceSatoshis: fullBlockPrice,
		HasEnd:                 state.HasEnd && state.Contiguous,
	}
	if quoteBody.HasEnd {
		quoteBody.EndNodeID = streamprotocol.NodeID(state.EndNodeID)
		quoteBody.EndNodeSeedHash, err = streamprotocol.ParseDigestHex(state.EndNodeSeed)
		if err != nil {
			return
		}
	}
	quote, err := streamseed.BuildProgramQuote(ctx, quoteBody, controlSigner)
	if err != nil {
		fmt.Fprintf(os.Stderr, "km: StreamSeed 节目报价失败 %s: %v\n", demand.MessageID, err)
		return
	}
	quotePath := "streamseed/" + quote.Digest.Hex() + "/program-quote.cbor"
	if err := service.Sessions.SaveExact(quotePath, quote.Message.Bytes()); err != nil {
		fmt.Fprintf(os.Stderr, "km: StreamSeed 节目报价落盘失败 %s: %v\n", demand.MessageID, err)
		return
	}
	connection, err := openStreamSeedBuyerConnection(ctx, demand, signaling, webrtcTransport, sellerHost)
	if err != nil {
		fmt.Fprintf(os.Stderr, "km: StreamSeed 连接买方失败 %s: %v\n", demand.MessageID, err)
		return
	}
	remote := connection.conn.RemotePublicKey()
	if remote == nil {
		connection.close()
		return
	}
	remoteRaw, err := remote.Raw()
	if err != nil || !bytes.Equal(remoteRaw, buyerRaw) {
		connection.close()
		fmt.Fprintln(os.Stderr, "km: StreamSeed 连接对端公钥与需求不一致")
		return
	}
	remoteKey, err := streamprotocol.NewChannelPublicKey(remoteRaw)
	if err != nil {
		connection.close()
		return
	}
	controlStream, err := newStreamOnConnection(ctx, connection.conn, streamseed.ProtocolID)
	if err != nil {
		connection.close()
		fmt.Fprintf(os.Stderr, "km: StreamSeed 控制流失败 %s: %v\n", demand.MessageID, err)
		return
	}
	var files sync.WaitGroup
	defer func() {
		_ = controlStream.Close()
		files.Wait()
		connection.close()
	}()
	stopControl := context.AfterFunc(ctx, func() { _ = controlStream.Close() })
	defer stopControl()
	if err := streamseed.WriteMessage(controlStream, quote.Message); err != nil {
		fmt.Fprintf(os.Stderr, "km: StreamSeed 发送节目报价失败 %s: %v\n", demand.MessageID, err)
		return
	}
	bitfsdebug.Log("keymaster.cc-cli", "streamseed.quote.sent", func() any {
		return map[string]any{"messageId": demand.MessageID, "programSeedHash": program.SeedHashHex, "quoteDigest": quote.Digest.Hex(), "hasEnd": quoteBody.HasEnd, "fullBlockPriceSatoshis": fullBlockPrice}
	})
	fmt.Printf("已发送 StreamSeed 节目报价 message=%s program=%s\n", demand.MessageID, program.SeedHashHex)
	if !quoteBody.HasEnd {
		// A live viewer can subscribe after the latest node was announced.
		// Repeat that announcement after the viewer's control stream is ready.
		select {
		case streamSeedNotice <- program.SeedHashHex:
		case <-ctx.Done():
		}
	}

	var activeRequests sync.Map
	nodeQuotes := make(map[[32]byte]*seller.QuoteResult)
	sendError := func(requestID [32]byte, code control.ErrorCode) bool {
		bitfsdebug.Log("keymaster.cc-cli", "streamseed.control.error", func() any {
			return map[string]any{"messageId": demand.MessageID, "requestId": hex.EncodeToString(requestID[:]), "code": code}
		})
		message, err := control.BuildControlError(ctx, control.ControlErrorBody{
			BuyerPublicKey: demandBinding.Buyer, SellerPublicKey: controlSigner.PublicKey(), RequestID: requestID, Code: code,
		}, controlSigner)
		if err != nil {
			fmt.Fprintf(os.Stderr, "km: StreamSeed 错误签名失败 %s: %v\n", demand.MessageID, err)
			return false
		}
		errorPath := "streamseed/" + quote.Digest.Hex() + "/errors/" + hex.EncodeToString(requestID[:]) + "-" + string(code) + ".cbor"
		if err := service.Sessions.SaveExact(errorPath, message.Bytes()); err != nil {
			fmt.Fprintf(os.Stderr, "km: StreamSeed 错误响应落盘失败 %s: %v\n", demand.MessageID, err)
			return false
		}
		if err := streamseed.WriteMessage(controlStream, message); err != nil {
			fmt.Fprintf(os.Stderr, "km: StreamSeed 错误响应失败 %s: %v\n", demand.MessageID, err)
			return false
		}
		return true
	}

	for {
		raw, err := streamseed.ReadFrame(controlStream)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			bitfsdebug.Log("keymaster.cc-cli", "streamseed.control.closed", func() any {
				return map[string]any{"messageId": demand.MessageID, "code": streamseed.CodeOf(err)}
			})
			return
		}
		requestID, decoded := streamseed.RequestIDForError(raw)
		if !decoded {
			requestID = demandBinding.ID
		}
		message, err := streamseed.VerifyNodeRequest(raw, remoteKey, quote, demandBinding, time.Now())
		if err != nil {
			if !sendError(requestID, streamSeedErrorCode(err)) {
				return
			}
			continue
		}
		request := message.Request()
		if _, active := activeRequests.Load(request.RequestID); active {
			if !sendError(request.RequestID, control.ErrorRateLimited) {
				return
			}
			continue
		}
		requestPath := "streamseed/" + quote.Digest.Hex() + "/requests/" + hex.EncodeToString(request.RequestID[:]) + ".cbor"
		if err := service.Sessions.SaveExact(requestPath, raw); err != nil {
			if !sendError(request.RequestID, control.ErrorInternal) {
				return
			}
			continue
		}
		bitfsdebug.Log("keymaster.cc-cli", "streamseed.request.verified", func() any {
			return map[string]any{"messageId": demand.MessageID, "requestId": hex.EncodeToString(request.RequestID[:]), "programSeedHash": request.ProgramSeedHash.Hex(), "nodeId": strconv.FormatUint(uint64(request.NodeID), 10), "nodeSeedHash": request.NodeSeedHash.Hex()}
		})
		var node *catalog.Node
		var currentState *catalog.StreamState
		if request.NodeSeedHash == request.ProgramSeedHash {
			if request.NodeID != 0 {
				if !sendError(request.RequestID, control.ErrorRequestBindingMismatch) {
					return
				}
				continue
			}
			programFile, programState, err := chosenCat.Program(ctx, request.ProgramSeedHash.Hex())
			if err != nil {
				if !sendError(request.RequestID, streamSeedErrorCode(err)) {
					return
				}
				continue
			}
			node = &catalog.Node{Entry: programFile.Entry, ProgramSeedHash: request.ProgramSeedHash.Hex(), NodeSeedHash: request.ProgramSeedHash.Hex(), NodeID: 0}
			currentState = programState
		} else {
			var err error
			node, currentState, err = chosenCat.Node(ctx, request.ProgramSeedHash.Hex(), request.NodeSeedHash.Hex(), uint64(request.NodeID))
			if err != nil {
				if !sendError(request.RequestID, streamSeedErrorCode(err)) {
					return
				}
				continue
			}
		}
		if quoteBody.HasEnd && (currentState == nil || !currentState.HasEnd || currentState.EndNodeID != state.EndNodeID || !stringsEqualHash(currentState.EndNodeSeed, state.EndNodeSeed)) {
			if !sendError(request.RequestID, control.ErrorArchiveIncomplete) {
				return
			}
			continue
		}
		nodeService := *service
		nodeService.Pricing = fixedBlockPricing{base: service.Pricing, fullBlock: quoteBody.FullBlockPriceSatoshis}
		sessionID := "ss-" + demand.MessageID + "/" + hex.EncodeToString(request.RequestID[:])
		// Retry the same verified request with the original Kind 1 bytes after
		// its file stream ends. The outbox continues to use the same quote.
		created := nodeQuotes[request.RequestID]
		if created == nil {
			created, err = nodeService.CreateQuote(ctx, seller.QuoteRequest{
				SessionID: sessionID, SellerID: hex.EncodeToString(service.Signer.PublicKey().Bytes()),
				BuyerPublicKey: buyer, SeedHashHex: node.NodeSeedHash,
			})
			if err != nil {
				if !sendError(request.RequestID, streamSeedErrorCode(err)) {
					return
				}
				continue
			}
			nodeQuotes[request.RequestID] = created
		}
		if created.BlockPrice != quoteBody.FullBlockPriceSatoshis {
			if !sendError(request.RequestID, control.ErrorPriceMismatch) {
				return
			}
			continue
		}
		if err := verifyStreamSeedNodeQuote(&nodeService, buyer, node, created.Kind1, quoteBody.FullBlockPriceSatoshis); err != nil {
			code := control.ErrorInternal
			if errors.Is(err, errNodeQuotePrice) {
				code = control.ErrorPriceMismatch
			} else if errors.Is(err, errNodeQuoteBinding) {
				code = control.ErrorRequestBindingMismatch
			}
			if !sendError(request.RequestID, code) {
				return
			}
			continue
		}
		stream, err := newStreamOnConnection(ctx, connection.conn, transport.ProtocolID)
		if err != nil {
			bitfsdebug.Log("keymaster.cc-cli", "streamseed.file.open_failed", func() any {
				return map[string]any{"sessionId": sessionID, "nodeId": request.NodeID, "error": err.Error()}
			})
			if !sendError(request.RequestID, control.ErrorContentUnavailable) {
				return
			}
			continue
		}
		session, err := transport.NewSession(stream)
		if err != nil {
			if !sendError(request.RequestID, control.ErrorContentUnavailable) {
				return
			}
			continue
		}
		stopSession := context.AfterFunc(ctx, func() { _ = session.Close() })
		activeRequests.Store(request.RequestID, struct{}{})
		files.Add(1)
		go func(service *seller.Seller, sessionID string, session *transport.Session) {
			defer files.Done()
			defer activeRequests.Delete(request.RequestID)
			defer stopSession()
			serveErr := service.Serve(ctx, sessionID, session)
			bitfsdebug.Log("keymaster.cc-cli", "streamseed.file.finish", func() any {
				return map[string]any{"sessionId": sessionID, "requestId": hex.EncodeToString(request.RequestID[:]), "error": serveErr}
			})
			if serveErr != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "km: StreamSeed 文件会话结束 session=%s: %v\n", sessionID, serveErr)
			}
		}(&nodeService, sessionID, session)
		bitfsdebug.Log("keymaster.cc-cli", "streamseed.file.opened", func() any {
			return map[string]any{"sessionId": sessionID, "nodeId": strconv.FormatUint(uint64(request.NodeID), 10), "nodeSeedHash": node.NodeSeedHash, "fullBlockPriceSatoshis": quoteBody.FullBlockPriceSatoshis}
		})
	}
}

func stringsEqualHash(left, right string) bool {
	return len(left) == len(right) && strings.EqualFold(left, right)
}

func runStreamSeedNotifications(
	ctx context.Context,
	roots *rootsManager,
	publish func(context.Context, string, []byte) error,
	privateKey channels.PrivateKey,
	requests <-chan string,
) {
	publicKey, err := channels.PublicKeyFromPrivate(privateKey)
	if err != nil {
		return
	}
	lastByStream := make(map[string]string)
	lastPublishedAt := make(map[string]time.Time)
	const reannounceAfter = 5 * time.Minute
	publishAvailable := func(requestedStream string) {
		for _, root := range roots.list() {
			if root.deleted || root.catalog == nil {
				continue
			}
			notifications, err := root.catalog.StreamNotifications(ctx, requestedStream)
			if err != nil {
				if ctx.Err() == nil {
					bitfsdebug.Log("keymaster.cc-cli", "streamseed.notification.scan_failed", func() any {
						return map[string]any{"rootId": root.root.ID, "error": err.Error()}
					})
				}
				continue
			}
			for _, notification := range notifications {
				if ctx.Err() != nil {
					return
				}
				if notification.ChannelPublisherKeyHex != hex.EncodeToString(publicKey.Bytes()) {
					continue
				}
				now := time.Now()
				if requestedStream == "" && lastByStream[notification.StreamID] == notification.NodeSeedHash && now.Sub(lastPublishedAt[notification.StreamID]) < reannounceAfter {
					continue
				}
				channel := "bsv8.streamseed.v1." + notification.StreamID
				messageID, err := channels.NewMessageID(rand.Reader)
				if err != nil {
					continue
				}
				signed, err := publicmessage.Sign(publicmessage.UnsignedMessage{
					Channel:       channel,
					FromPublicKey: publicKey,
					MessageID:     messageID,
					IssuedAtMs:    now.UnixMilli(),
					ExpiresAtMs:   now.Add(10 * time.Minute).UnixMilli(),
					Body: map[string]any{
						"nodeId":       strconv.FormatUint(notification.NodeID, 10),
						"nodeSeedHash": notification.NodeSeedHash,
					},
				}, privateKey)
				if err != nil {
					continue
				}
				encoded, err := publicmessage.Marshal(signed)
				if err != nil {
					continue
				}
				if err := publish(ctx, channel, encoded); err != nil {
					continue
				}
				lastByStream[notification.StreamID] = notification.NodeSeedHash
				lastPublishedAt[notification.StreamID] = now
				bitfsdebug.Log("keymaster.cc-cli", "streamseed.notification.published", func() any {
					return map[string]any{"streamIdHex": notification.StreamID, "nodeId": notification.NodeID, "nodeSeedHash": notification.NodeSeedHash}
				})
			}
		}
	}
	publishAvailable("")
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			publishAvailable("")
		case streamID := <-requests:
			publishAvailable(streamID)
		}
	}
}
