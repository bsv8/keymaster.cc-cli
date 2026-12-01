package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/StreamSeed/protocol"
	"github.com/bsv8/keymaster.cc-cli/internal/session"
	"github.com/bsv8/keymaster.cc-cli/internal/streamseed"
)

func cmdLive(g globalFlags, args []string) int {
	if len(args) > 0 && args[0] == "publish" {
		if err := cmdLivePublish(g, args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "km live publish:", err)
			return exitError
		}
		return exitOK
	}
	if len(args) == 0 || args[0] != "ingest" {
		fmt.Fprintln(os.Stderr, "用法: km live publish --aunel URL --network test --max-publication-fee SAT --title TITLE --cover FILE --width N --height N < input.mp4")
		return exitUsage
	}
	flags := flag.NewFlagSet("km live ingest", flag.ContinueOnError)
	root := flags.String("sell-root", "", "km daemon 已配置的售卖目录")
	key := flags.String("channel-public-key", "", "售卖钱包的压缩公钥")
	title := flags.String("title", "", "直播标题")
	description := flags.String("description", "", "直播简介")
	coverPath := flags.String("cover", "", "封面文件")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 || *root == "" || *key == "" || *title == "" || *coverPath == "" {
		flags.Usage()
		return exitUsage
	}

	if err := runLiveIngest(*root, *key, *title, *description, *coverPath); err != nil {
		fmt.Fprintln(os.Stderr, "km live ingest:", err)
		return exitError
	}
	return exitOK
}

func runLiveIngest(root, key, title, description, coverPath string) error {
	keyBytes, err := hex.DecodeString(key)
	if err != nil {
		return fmt.Errorf("频道公钥: %w", err)
	}
	channelKey, err := protocol.NewChannelPublicKey(keyBytes)
	if err != nil {
		return err
	}
	cover, err := readLiveCover(coverPath)
	if err != nil {
		return err
	}
	publisher, err := streamseed.NewPublisher(root, title, description, http.DetectContentType(cover), cover, channelKey)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	streamID := publisher.Program.StreamID().Hex()
	if err := encoder.Encode(struct {
		StreamID string `json:"streamId"`
	}{streamID}); err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
	defer stop()
	end, err := publisher.Ingest(ctx, os.Stdin)
	if err != nil {
		return err
	}
	return encoder.Encode(struct {
		StreamID        string `json:"streamId"`
		EndNodeID       string `json:"endNodeId"`
		EndNodeSeedHash string `json:"endNodeSeedHash"`
	}{streamID, strconv.FormatUint(uint64(end.Document().NodeID), 10), end.SeedHash().Hex()})
}

func readLiveCover(coverPath string) ([]byte, error) {
	file, err := os.Open(coverPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	cover, err := io.ReadAll(io.LimitReader(file, protocol.MaxCoverBytes+1))
	if err != nil {
		return nil, err
	}
	if len(cover) == 0 || len(cover) > protocol.MaxCoverBytes {
		return nil, fmt.Errorf("封面大小无效")
	}
	return cover, nil
}

func cmdLivePublish(g globalFlags, args []string) error {
	flags := flag.NewFlagSet("km live publish", flag.ContinueOnError)
	var request kmapi.LivePublishBeginRequest
	flags.StringVar(&request.AunelOrigin, "aunel", "", "Aunel origin")
	flags.StringVar(&request.Network, "network", "", "发布网络 test 或 main")
	flags.StringVar(&request.Title, "title", "", "直播标题")
	flags.StringVar(&request.Description, "description", "", "直播简介")
	flags.IntVar(&request.Width, "width", 0, "视频宽度")
	flags.IntVar(&request.Height, "height", 0, "视频高度")
	flags.Uint64Var(&request.MaxPublicationFeeSatoshis, "max-publication-fee", 0, "发布交易矿工费上限（聪）")
	coverPath := flags.String("cover", "", "封面文件")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || request.AunelOrigin == "" || (request.Network != "test" && request.Network != "main") ||
		request.Title == "" || request.Width <= 0 || request.Height <= 0 || request.MaxPublicationFeeSatoshis == 0 || *coverPath == "" {
		return fmt.Errorf("请填写 Aunel 地址、网络、标题、封面、宽高与发布费上限")
	}
	cover, err := readLiveCover(*coverPath)
	if err != nil {
		return err
	}
	base, err := session.ResolveBaseURL(g.api, g.dataDir)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	client, err := session.DialExternal(ctx, base)
	if err != nil {
		return fmt.Errorf("连接已运行的 km daemon: %w", err)
	}
	defer client.Close()
	begin, err := client.CallWithBinary(ctx, kmapi.MethodLivePublishBegin, request, map[string][]byte{"cover": cover})
	if err != nil {
		return err
	}
	var started kmapi.LivePublishBeginResult
	if err := json.Unmarshal(begin.Result, &started); err != nil {
		return err
	}
	live := kmapi.LivePublishSessionRequest{SessionID: started.SessionID}
	finished := false
	defer func() {
		if finished {
			return
		}
		abortCtx, abortCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer abortCancel()
		if _, err := client.Call(abortCtx, kmapi.MethodLivePublishAbort, live); err != nil {
			fmt.Fprintln(os.Stderr, "取消直播输入:", err)
		}
	}()
	encoder := json.NewEncoder(os.Stdout)
	if err := encoder.Encode(started); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
	defer stop()
	buffer := make([]byte, 64*1024)
	for {
		n, readErr := os.Stdin.Read(buffer)
		if n > 0 {
			if _, err := client.CallWithBinary(ctx, kmapi.MethodLivePublishAppend, live, map[string][]byte{"media": buffer[:n]}); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	end, err := client.Call(ctx, kmapi.MethodLivePublishFinish, live)
	if err != nil {
		return err
	}
	finished = true
	return encoder.Encode(end)
}
