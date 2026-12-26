// Package session connects CLI commands to a running km daemon over WebSocket.
package session

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/keymaster.cc-cli/internal/appconfig"
	"github.com/bsv8/keymaster.cc-cli/internal/datadir"
)

type Session struct {
	Client  *kmapi.UnifiedClient
	DataDir string
	APIURL  string
}

// Close 只关闭客户端连接，后台和已提交的任务继续运行。
func (s *Session) Close() error {
	if s == nil || s.Client == nil {
		return nil
	}
	return s.Client.Close()
}

// Candidate 是一级回退候选。
type Candidate struct {
	// Source 是候选来源："显式 --api" 或 "本机配置"。
	Source string
	URL    string
}

// ResolveLayout 解析数据目录布局。
func ResolveLayout(dataDir string) (datadir.Layout, error) {
	return datadir.Resolve(dataDir)
}

// ValidateAPIURL 在探测前拒绝不支持的协议与畸形地址，使其明确报错而不
// 回退到本地钱包。支持 http/https 基地址与显式 ws/wss 地址。
func ValidateAPIURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("API 地址非法: %w", err)
	}
	switch u.Scheme {
	case "http", "https", "ws", "wss":
	default:
		return fmt.Errorf("API 地址协议不支持 %q，只支持 http/https/ws/wss", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("API 地址缺少主机: %q", raw)
	}
	return nil
}

// IsConnectionFailure 报告是否为连接失败（拒绝、超时、DNS），这类失败才
// 允许尝试下一级。业务错误、协议不兼容与调用者取消永不回退。
func IsConnectionFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var terr *kmapi.TransportError
	if errors.As(err, &terr) {
		if errors.Is(terr.Err, context.Canceled) {
			return false
		}
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return false
}

// ResolveBaseURL 为只操作指定后台的命令解析单个地址。
func ResolveBaseURL(explicitAPI, dataDir string) (string, error) {
	cands, err := candidates(explicitAPI, dataDir)
	if err != nil {
		return "", err
	}
	if len(cands) == 0 {
		return "", fmt.Errorf("无本机配置且未提供 --api，请提供 --api 或先运行 km daemon（未初始化时用浏览器完成初始化）")
	}
	return cands[0].URL, nil
}

// normalize 去空格并裁尾斜杠，用于候选去重。
func normalize(raw string) string {
	return strings.TrimSuffix(strings.TrimSpace(raw), "/")
}

// settingsAddr reads the effective port for an initialized local wallet.
func settingsAddr(dataDir string) (string, error) {
	dir := dataDir
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("请提供 --api（无法定位数据目录）: %w", err)
		}
		dir = filepath.Join(home, ".km")
	}
	store := appconfig.New(dir)
	if _, err := os.Stat(store.InfoPath()); os.IsNotExist(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if err := store.Load(); err != nil {
		return "", err
	}
	_, settings, err := store.Snapshot()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("http://127.0.0.1:%d", settings.Port), nil
}

// candidates 按优先级构造去重后的候选：显式 --api → 本机配置地址。
// 显式地址非法直接报错；本机配置损坏直接报错；都没有则返回空列表。
func candidates(explicitAPI, dataDir string) ([]Candidate, error) {
	var out []Candidate
	seen := map[string]bool{}
	add := func(source, u string) {
		n := normalize(u)
		if n == "" || seen[n] {
			return
		}
		seen[n] = true
		out = append(out, Candidate{Source: source, URL: n})
	}
	if strings.TrimSpace(explicitAPI) != "" {
		n := normalize(explicitAPI)
		if err := ValidateAPIURL(n); err != nil {
			return nil, err
		}
		add("显式 --api", n)
	}
	addr, err := settingsAddr(dataDir)
	if err != nil {
		if strings.TrimSpace(explicitAPI) == "" {
			return nil, err
		}
		return out, nil
	}
	if addr != "" {
		add("本机配置", addr)
	}
	return out, nil
}

func DialExternal(ctx context.Context, rawURL string) (*kmapi.UnifiedClient, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ws, err := kmapi.DialWS(dialCtx, rawURL, kmapi.ClientInfo{Name: "km-cli", Version: "v1"})
	if err != nil {
		return nil, err
	}
	u := kmapi.NewUnifiedWS(ws)
	// 握手后业务探测：版本不兼容直接返回，不换后台。
	st, err := u.Status(ctx)
	if err != nil {
		_ = ws.Close()
		return nil, err
	}
	if err := kmapi.CheckIdentity(st); err != nil {
		_ = ws.Close()
		return nil, err
	}
	return u, nil
}

// OpenSession 仅在连接失败时从显式地址回退到本机已运行的后台。
func OpenSession(ctx context.Context, explicitAPI, dataDir string) (*Session, string, error) {
	layout, err := ResolveLayout(dataDir)
	if err != nil {
		return nil, "", err
	}

	cands, err := candidates(explicitAPI, layout.Dir)
	if err != nil {
		return nil, "", err
	}
	var failures []string
	for _, c := range cands {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		client, perr := DialExternal(ctx, c.URL)
		if perr == nil {
			return &Session{
				Client:  client,
				DataDir: layout.Dir,
				APIURL:  c.URL,
			}, fallbackWarning(explicitAPI, c, failures), nil
		}
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		if !IsConnectionFailure(perr) {
			return nil, "", perr
		}
		failures = append(failures, fmt.Sprintf("%s %s 连接失败（%v）", c.Source, c.URL, perr))
	}

	failures = append(failures, "没有可连接的后台，请先启动 km daemon 或检查 --api 地址")
	return nil, "", errors.New(strings.Join(failures, "；"))
}

// fallbackWarning 描述回退结果：直连首选候选成功时返回 ""；显式地址
// 失败后落到其他后台时讲清当前操作的不是远端钱包。
func fallbackWarning(explicitAPI string, used Candidate, failures []string) string {
	if len(failures) == 0 {
		return ""
	}
	warning := strings.Join(failures, "；") + "，改用" + used.Source + " " + used.URL
	if strings.TrimSpace(explicitAPI) != "" {
		warning += "（显式 --api 未连接，当前操作的是本地钱包，非远程）"
	}
	return warning
}
