// Command km is the single Keymaster binary: installer, background daemon,
// CLI and embedded Web UI.
//
// New model:
//
//	km install [--data-dir DIR]     install binary + systemd unit (repeatable)
//	km daemon [--data-dir DIR]      run background (serves Web for init when fresh), locked start otherwise
//	km info [--api URL]             network, lock, address, QR, balance
//	km get <seed> [--api URL]       submit task, stream progress, disconnect safe
//
// The daemon is the sole owner. CLI clients never read private keys. Old -server/-out/-admin/-config entry points
// are retired: they exit with usage guidance instead of starting a second
// execution mode.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bsv8/KeymasterAPIProtocol/kmapi"
	"github.com/bsv8/keymaster.cc-cli/internal/daemonrun"
	"github.com/bsv8/keymaster.cc-cli/internal/keyora"
	"github.com/bsv8/keymaster.cc-cli/internal/session"
	"github.com/bsv8/keymaster.cc-cli/internal/tray"
)

const (
	exitOK              = 0
	exitError           = 1
	exitUsage           = 2
	exitIncompleteFunds = 3
	exitCancelled       = 4
)

func main() {
	configureDebug()
	os.Exit(run(os.Args[1:]))
}

type globalFlags struct {
	dataDir string
	api     string
}

func parseGlobal(args []string) (globalFlags, []string, error) {
	var g globalFlags
	rest := []string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--data-dir" && i+1 < len(args) {
			g.dataDir = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "--data-dir=") {
			g.dataDir = strings.TrimPrefix(a, "--data-dir=")
			continue
		}
		if a == "--api" && i+1 < len(args) {
			g.api = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "--api=") {
			g.api = strings.TrimPrefix(a, "--api=")
			continue
		}
		if a == "--help" || a == "-h" {
			return g, []string{"help"}, nil
		}
		rest = append(rest, a)
	}
	return g, rest, nil
}

func run(args []string) int {
	// Retire old execution modes explicitly.
	for _, a := range args {
		switch {
		case a == "-server" || strings.HasPrefix(a, "-server=") ||
			a == "-out" || strings.HasPrefix(a, "-out=") ||
			a == "-admin" || strings.HasPrefix(a, "-admin=") ||
			a == "-config" || strings.HasPrefix(a, "-config=") ||
			a == "-listen" || strings.HasPrefix(a, "-listen=") ||
			a == "-discover" || strings.HasPrefix(a, "-discover=") ||
			a == "-legacy-direct" || a == "-discover=false":
			fmt.Fprintln(os.Stderr, "km: 旧入口已退役，请使用新命令：km install | daemon | info | get <seed>")
			usage(os.Stderr)
			return exitUsage
		case a == "-h" || a == "--help":
			// handled below
		}
	}
	g, rest, err := parseGlobal(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "km:", err)
		return exitUsage
	}
	if len(args) == 0 {
		return cmdDaemon(g, nil)
	}
	if len(rest) == 0 {
		usage(os.Stderr)
		return exitUsage
	}
	cmd, cmdArgs := rest[0], rest[1:]
	switch cmd {
	case "help":
		usage(os.Stdout)
		return exitOK
	case "install":
		return cmdInstall(g, cmdArgs)
	case "init":
		fmt.Fprintln(os.Stderr, "km: 终端初始化已退役，请先启动后台再用浏览器完成初始化：km daemon [--data-dir DIR]，然后打开页面上的新建/导入钱包")
		usage(os.Stderr)
		return exitUsage
	case "daemon":
		return cmdDaemon(g, cmdArgs)
	case "internal-tray":
		return cmdInternalTray()
	case "info":
		return cmdInfo(g, cmdArgs)
	case "get":
		return cmdGet(g, cmdArgs)
	case "live":
		return cmdLive(g, cmdArgs)
	case "service":
		return cmdService(g, cmdArgs)
	default:
		// A bare seed hash without subcommand is the old download mode.
		if isSeedHash(cmd) && len(cmdArgs) == 0 {
			fmt.Fprintln(os.Stderr, "km: 旧下载入口已退役，请先启动后台再使用：km daemon / km get <seed>")
			usage(os.Stderr)
			return exitUsage
		}
		fmt.Fprintf(os.Stderr, "km: 未知命令 %q\n", cmd)
		usage(os.Stderr)
		return exitUsage
	}
}

func usage(w io.Writer) {
	fmt.Fprintln(w, `用法:
  km live ingest --sell-root DIR --channel-public-key HEX --title TITLE --cover FILE
                         从标准输入接收单轨 fMP4，在售卖目录生成签名媒体节点和 END
  km install [--data-dir DIR]   安装程序、检查初始化状态、生成系统服务
  km                       启动桌面后台与托盘
  km daemon [--data-dir DIR] [--port PORT] [--no-tray]
                         运行后台；未初始化时 serve Web 供浏览器初始化，已有钱包时以锁定状态启动；--port 只覆盖本次监听端口，不写回文件；默认启用 Web Admin 与托盘
  km daemon --no-tray --keyora-socket PATH --keyora-token-file PATH [--data-dir DIR]
                         Linux 服务从 Keyora 领取 WALLET_PASSWORD 解密本机 KeyHold
  km info [--api URL] [--data-dir DIR]
  km get <seedhashhex> [--api URL] [--data-dir DIR]
  km service <install|uninstall|status|start|stop|restart> [--data-dir DIR]

全局选项:
  --data-dir DIR   数据目录（默认 ~/.km；系统服务建议 /var/lib/km）
  --api URL        后台 HTTP 地址，如 http://127.0.0.1:2100（默认读本机 settings/overrides.json）

说明:
  后台仅监听 127.0.0.1，无 token；远程访问由用户反向代理与认证负责，远程解锁请用 HTTPS。
  初始化在浏览器完成（新建/导入 KeyHold，网络最后选择，key.json 只存纯 KeyHold）；终端不再提供 init。
  info/get 只连接运行中的后台，请先启动 km daemon。退出客户端不会停止后台。`)
}

func isSeedHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func cmdDaemon(g globalFlags, args []string) int {
	noTray := false
	var source keyora.Source
	port := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "--keyora-socket", "--keyora-token-file":
			i++
			if i >= len(args) || !filepath.IsAbs(args[i]) || runtime.GOOS != "linux" {
				fmt.Fprintln(os.Stderr, "km: Keyora 需要 Linux 上的绝对路径")
				return exitUsage
			}
			if a == "--keyora-socket" {
				source.Socket = args[i]
			} else {
				source.TokenFile = args[i]
			}
		case "--no-tray", "--no-tray=true":
			noTray = true
		case "--no-tray=false":
			noTray = false
		default:
			if v, ok := strings.CutPrefix(a, "--port="); ok {
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 || n > 65535 {
					fmt.Fprintln(os.Stderr, "km: --port 必须是 1-65535")
					return exitUsage
				}
				port = n
				continue
			}
			if a == "--port" {
				i++
				if i >= len(args) {
					fmt.Fprintln(os.Stderr, "用法: km daemon [--data-dir DIR] [--port PORT] [--no-tray]")
					return exitUsage
				}
				n, err := strconv.Atoi(args[i])
				if err != nil || n < 1 || n > 65535 {
					fmt.Fprintln(os.Stderr, "km: --port 必须是 1-65535")
					return exitUsage
				}
				port = n
				continue
			}
			fmt.Fprintln(os.Stderr, "用法: km daemon [--data-dir DIR] [--port PORT] [--no-tray]")
			return exitUsage
		}
	}
	layout, err := session.ResolveLayout(g.dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "km:", err)
		return exitError
	}
	// Windows: when launched by SCM, run under the service host so Stop
	// maps to the same orderly shutdown with bounded cleanup.
	if handled, code := runAsWindowsServiceIfNeeded(layout.Dir); handled {
		return code
	}
	var keyoraSource *keyora.Source
	if source.Socket != "" || source.TokenFile != "" {
		if source.Socket == "" || source.TokenFile == "" || !noTray {
			fmt.Fprintln(os.Stderr, "km: Keyora 模式需同时指定 --no-tray、--keyora-socket 和 --keyora-token-file")
			return exitUsage
		}
		keyoraSource = &source
	}
	mode := daemonrun.TrayAuto
	if noTray {
		mode = daemonrun.TrayNever
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Ctrl-C keeps the historic exit code; all lifecycle rules
	// (tray isolation, serialized restart, close-and-wait) live in
	// daemonrun. Uninitialized dirs start to serve Web init; partial
	// dirs, lock conflicts and startup failures are reported there.
	return daemonrun.Run(ctx, daemonrun.Options{
		DataDir:          layout.Dir,
		Port:             port,
		Tray:             mode,
		Keyora:           keyoraSource,
		ExitCodeOnSignal: exitCancelled,
	})
}

// cmdInternalTray is the hidden tray child entry: same binary, no wallet,
// no keys, no config, no locks, no business APIs. Stdin/stdout carry only
// control frames; stderr carries diagnostics. It is never shown in usage.
func cmdInternalTray() int {
	// Refuse a terminal stdin: the child protocol needs a pipe from the
	// daemon parent; an interactive shell would block forever on input
	// with a stale tray showing.
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprintln(os.Stderr, "km: internal-tray 是内部入口，不能直接运行（由 km daemon 按需启动）")
		return exitUsage
	}
	logf := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
	return tray.RunChild(os.Stdin, os.Stdout, logf)
}

func cmdInfo(g globalFlags, args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "km info 不接受参数")
		return exitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sess, warning, err := session.OpenSession(ctx, g.api, g.dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "km:", err)
		return exitError
	}
	defer sess.Close()
	if warning != "" {
		fmt.Fprintln(os.Stderr, "km: 提示:", warning)
	}
	info, err := sess.Client.Info(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "km:", err)
		return exitError
	}
	// Render: mode, network, lock, address, QR, balance with time/cache/error.
	network := info.Network
	locked := info.Locked
	address := info.Address
	fmt.Printf("模式: 外部后台（CLI 退出后台继续）\n")
	fmt.Printf("后台: %s\n", sess.APIURL)
	fmt.Printf("数据目录: %s\n", sess.DataDir)
	if network != "" {
		fmt.Printf("网络: %s\n", network)
	}
	if locked {
		fmt.Println("状态: 已锁定")
	} else {
		fmt.Println("状态: 已解锁")
	}
	if address != "" {
		fmt.Printf("收款地址: %s\n", address)
		printQR(address)
	}
	cached := info.Cached != nil && *info.Cached
	if info.Error != nil && *info.Error != "" {
		fmt.Printf("余额查询失败: %s\n", *info.Error)
		if cached {
			fmt.Println("（显示缓存，已标明时间，非实时）")
		}
	} else {
		if info.TotalSats != nil {
			fmt.Printf("余额: %d sats", *info.TotalSats)
			if info.AvailableSats != nil {
				fmt.Printf("（可用 %d", *info.AvailableSats)
				if info.AllocatedSats != nil {
					fmt.Printf("，占用 %d", *info.AllocatedSats)
				}
				fmt.Print("）")
			}
			fmt.Println()
		} else if info.AvailableSats != nil {
			fmt.Printf("可用余额: %d sats\n", *info.AvailableSats)
		}
		if info.QueryTime != nil && *info.QueryTime != "" {
			if cached {
				fmt.Printf("查询时间: %s（缓存）\n", *info.QueryTime)
			} else {
				fmt.Printf("查询时间: %s\n", *info.QueryTime)
			}
		}
	}
	if !info.Connected {
		fmt.Fprintln(os.Stderr, "km: 后台未连接")
		return exitError
	}
	return exitOK
}

func cmdGet(g globalFlags, args []string) int {
	cancel := false
	rest := []string{}
	for _, a := range args {
		if a == "--cancel" {
			cancel = true
			continue
		}
		rest = append(rest, a)
	}
	if len(rest) != 1 {
		fmt.Fprintln(os.Stderr, "用法: km get <seedhashhex> [--cancel]")
		return exitUsage
	}
	seed := strings.ToLower(strings.TrimSpace(rest[0]))
	if !isSeedHash(seed) {
		fmt.Fprintln(os.Stderr, "km: seedhashhex 无效（64 hex）")
		return exitUsage
	}
	if cancel {
		return cmdGetCancel(g, seed)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sess, warning, err := session.OpenSession(ctx, g.api, g.dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "km:", err)
		return exitError
	}
	defer sess.Close()
	if warning != "" {
		fmt.Fprintln(os.Stderr, "km: 提示:", warning)
	}
	client := sess.Client
	fmt.Fprintln(os.Stderr, "模式: 外部后台（Ctrl-C 只停显示，后台继续）")
	if _, err := client.CreateTask(ctx, seed); err != nil {
		fmt.Fprintln(os.Stderr, "km:", err)
		return exitError
	}
	fmt.Printf("已提交下载任务: %s（后台落入默认下载根；断开只停显示，后台继续）\n", seed)
	// Progress via the unified subscription (snapshot first, then changes).
	// Request cancellation never cancels the task itself; only explicit
	// cancel does.
	for {
		terminal, resync := watchTaskProgress(ctx, client, seed)
		if terminal != "" {
			switch terminal {
			case "done":
				// Session.Close waits for the execution goroutine and
				// index/refresh收尾, not just the state string.
				return exitOK
			case "failed":
				return exitError
			case "cancelled":
				return exitCancelled
			}
		}
		if resync {
			// Gap/overflow/instance change: query the original task once,
			// render it, then resubscribe. Never repurchase here.
			task, err := client.GetTask(ctx, seed)
			if err != nil {
				fmt.Fprintln(os.Stderr, "km:", err)
				fmt.Fprintln(os.Stderr, "km: 已提交任务，查询失败不重复采购；请重新 km get 查询原任务")
				return exitError
			}
			if st := renderTaskProgress(seed, task); st != "" {
				switch st {
				case "done":
					return exitOK
				case "failed":
					return exitError
				case "cancelled":
					return exitCancelled
				}
			}
			continue
		}
		if ctx.Err() != nil {
			fmt.Fprintln(os.Stderr, "已断开显示，后台继续（重新 km get 可查询；取消用 km get --cancel）")
			return exitOK
		}
		// Subscribe ended (transport error or old backend): report like a
		// failed poll, never repurchase.
		fmt.Fprintln(os.Stderr, "km: 订阅中断")
		fmt.Fprintln(os.Stderr, "km: 已提交任务，查询失败不重复采购；请重新 km get 查询原任务")
		return exitError
	}
}

// watchTaskProgress streams one subscription until a terminal task state,
// a resync request, a transport failure, or command cancellation.
// Returns the terminal state ("" when none) and whether resync was requested.
// Cancellation is reported through ctx and handled by the caller.
func watchTaskProgress(ctx context.Context, client *kmapi.UnifiedClient, seed string) (terminal string, resync bool) {
	var done string
	err := client.SubscribeEvents(ctx, []string{kmapi.TopicTask},
		func(snap kmapi.SnapshotEvent) {
			tasks := snapshotTasks(snap, seed)
			for _, t := range tasks {
				if st := renderTaskProgress(seed, t); st != "" {
					done = st
				}
			}
		},
		func(env kmapi.EventEnvelope) bool {
			if env.Topic != kmapi.TopicTask {
				return true
			}
			if env.EntityID == nil || *env.EntityID != seed {
				return true
			}
			task, err := envelopeTask(env)
			if err != nil {
				return true
			}
			if st := renderTaskProgress(seed, task); st != "" {
				done = st
				return false
			}
			return true
		},
		func() bool {
			resync = true
			return false
		})
	if done != "" {
		return done, false
	}
	if resync {
		return "", true
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "km:", err)
	}
	return "", false
}

// snapshotTasks extracts our task from a snapshot (first frame, no loss).
func snapshotTasks(snap kmapi.SnapshotEvent, seed string) []kmapi.Task {
	if snap.State == nil {
		return nil
	}
	raw, ok := snap.State[kmapi.TopicTask]
	if !ok || raw == nil {
		return nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var list kmapi.TaskList
	if err := json.Unmarshal(encoded, &list); err != nil {
		// Single-task shape fallback (forward tolerance).
		var one kmapi.Task
		if err := json.Unmarshal(encoded, &one); err != nil || one.SeedHashHex != seed {
			return nil
		}
		return []kmapi.Task{one}
	}
	var out []kmapi.Task
	for _, t := range list.Tasks {
		if t.SeedHashHex == seed {
			out = append(out, t)
		}
	}
	return out
}

// envelopeTask decodes a task change payload.
func envelopeTask(env kmapi.EventEnvelope) (kmapi.Task, error) {
	var task kmapi.Task
	if env.Data == nil {
		return task, fmt.Errorf("任务事件缺少数据")
	}
	raw, err := json.Marshal(env.Data)
	if err != nil {
		return task, err
	}
	if err := json.Unmarshal(raw, &task); err != nil {
		return task, err
	}
	return task, nil
}

// renderTaskProgress prints one task state; returns the terminal state or "".
func renderTaskProgress(seed string, task kmapi.Task) string {
	state := task.State
	detail := ""
	if task.Detail != nil {
		detail = *task.Detail
	}
	fmt.Printf("任务 %s: %s %d/%d %s\n", seed, state, task.BlocksDone, task.BlocksTotal, detail)
	if len(task.Recommended) > 0 {
		fmt.Printf("推荐名: %s\n", strings.Join(task.Recommended, ", "))
	}
	switch state {
	case "done":
		if task.FinalPath != nil && *task.FinalPath != "" {
			fmt.Printf("完成: %s\n", *task.FinalPath)
		}
		return "done"
	case "failed":
		if task.Error != nil {
			fmt.Fprintln(os.Stderr, "km: 下载失败:", *task.Error)
		}
		return "failed"
	case "cancelled":
		fmt.Println("已取消")
		return "cancelled"
	}
	return ""
}

// cmdGetCancel sends cancellation to the selected running daemon only.
func cmdGetCancel(g globalFlags, seed string) int {
	base, err := session.ResolveBaseURL(g.api, g.dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "km:", err)
		return exitError
	}
	if err := session.ValidateAPIURL(base); err != nil {
		fmt.Fprintln(os.Stderr, "km:", err)
		return exitError
	}
	probe, err := session.DialExternal(context.Background(), base)
	if err == nil {
		defer probe.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var st kmapi.Status
	if err == nil {
		st, err = probe.Status(ctx)
	}
	if err != nil {
		if session.IsConnectionFailure(err) {
			fmt.Fprintln(os.Stderr, "km: 无法取消任务，请先启动 km daemon 或检查 --api 地址")
		}
		fmt.Fprintln(os.Stderr, "km:", err)
		return exitError
	}
	if err := kmapi.CheckIdentity(st); err != nil {
		fmt.Fprintln(os.Stderr, "km:", err)
		return exitError
	}
	cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer ccancel()
	if err := probe.CancelTask(cctx, seed); err != nil {
		fmt.Fprintln(os.Stderr, "km:", err)
		return exitError
	}
	fmt.Println("已取消（停止新增采购，有界收尾；资金证据保留）")
	return exitOK
}
