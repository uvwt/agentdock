package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/uvwt/agentdock/cmd/agentdock/internal/logx"
	"github.com/uvwt/agentdock/internal/app"
	"github.com/uvwt/agentdock/internal/config"
	"github.com/uvwt/agentdock/internal/desktopcontrol"
	"github.com/uvwt/agentdock/internal/desktopruntime"
	"github.com/uvwt/agentdock/internal/httpx"
	"github.com/uvwt/agentdock/internal/mcp"
	"github.com/uvwt/agentdock/internal/nexusbridge"
	"github.com/uvwt/agentdock/internal/publicartifacts"
	"github.com/uvwt/agentdock/internal/selfupdate"
	"github.com/uvwt/agentdock/internal/startupdiag"
)

func runServer(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	serverConfigStartedAt := time.Now()
	// 旧 Nexus 环境凭据已被配对身份取代。启动前主动清除，避免废弃密钥
	// 继续留在进程环境并被后续启动的本地工具继承。
	_ = os.Unsetenv("AGENTDOCK_NEXUS_ENDPOINT")
	_ = os.Unsetenv("AGENTDOCK_NEXUS_TOKEN")
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	flags := newCommandFlagSet("agentdock", stderr)
	flags.StringVar(&cfg.Host, "host", cfg.Host, "HTTP 监听地址")
	flags.IntVar(&cfg.Port, "port", cfg.Port, "HTTP 监听端口")
	flags.StringVar(&cfg.LogLevel, "log-level", cfg.LogLevel, "日志级别：debug、info、warn、error")
	mcpAppsMode := string(cfg.MCPAppsMode)
	flags.StringVar(&mcpAppsMode, "mcp-apps-mode", mcpAppsMode, "聊天卡片模式：full、compact、off")
	flags.BoolVar(&cfg.BrowserEnabled, "browser-enabled", cfg.BrowserEnabled, "开启可选的浏览器自动化工具")
	flags.StringVar(&cfg.BrowserExecutablePath, "browser-executable-path", cfg.BrowserExecutablePath, "可选：本机 Chrome、Chromium 或 Edge 可执行文件的绝对路径")
	flags.StringVar(&cfg.BrowserCDPURL, "browser-cdp-url", cfg.BrowserCDPURL, "可选：附加到本机已有的 Chromium CDP 端点")
	flags.BoolVar(&cfg.BrowserReuseExistingCDP, "browser-reuse-existing-cdp", cfg.BrowserReuseExistingCDP, "先复用本机唯一的已有 CDP 浏览器，没有再新启动")
	flags.BoolVar(&cfg.Stdio, "stdio", cfg.Stdio, "通过 stdio 提供 JSON-RPC 服务")
	if wantsHelp(args) {
		writeRootCommandHelp(stdout, flags)
		return nil
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("未知命令或参数：%s", flags.Arg(0))
	}
	parsedMCPAppsMode, err := config.ParseMCPAppsMode(mcpAppsMode)
	if err != nil {
		return err
	}
	cfg.MCPAppsMode = parsedMCPAppsMode
	if err := cfg.Normalize(); err != nil {
		return err
	}
	if err := cfg.ValidateAuth(); err != nil {
		return err
	}
	identity, identityErr := nexusbridge.Load(cfg.AgentDockHome)
	if identityErr == nil {
		// Nexus 地址和 Device Token 只来自配对身份，避免环境变量、控制面板与
		// 配对文件形成多套凭据来源和不明确的优先级。
		cfg.NexusEndpoint = identity.Endpoint
		cfg.NexusDeviceToken = identity.DeviceToken
	} else if identityErr != nil && !errors.Is(identityErr, os.ErrNotExist) {
		slog.Error("NexusDock device identity ignored", "error", identityErr)
	}
	logx.Setup(cfg.LogLevel, stderr)
	startupdiag.Log(slog.Default(), "core", "server_config", serverConfigStartedAt)

	repairStartedAt := time.Now()
	repairErr := selfupdate.RepairDesktopRuntimeIfNeeded(ctx, stderr)
	if repairErr != nil {
		startupdiag.Log(slog.Default(), "core", "desktop_runtime_repair", repairStartedAt, slog.String("result", "skipped"))
		// Windows v0.7.4 及更早版本只会替换 core。新版 core 启动时尝试补齐同版本控制面板，
		// 失败不应阻断 MCP 服务启动；保留明确日志并在下次启动继续重试。
		slog.Warn("desktop runtime repair skipped", "error", repairErr)
	} else {
		startupdiag.Log(slog.Default(), "core", "desktop_runtime_repair", repairStartedAt, slog.String("result", "ok"))
	}
	slog.Info("server starting", "agentdock_home", cfg.AgentDockHome, "agentdock_default_dir", cfg.AgentDockDefaultDir, "path_model", config.PathModel, "host", cfg.Host, "port", cfg.Port, "stdio", cfg.Stdio, "log_level", cfg.LogLevel, "recall_enabled", cfg.NexusEndpoint != "", "nexus_enabled", cfg.NexusEndpoint != "", "mcp_apps_mode", cfg.MCPAppsMode, "browser_enabled", cfg.BrowserEnabled)
	runtimeInitStartedAt := time.Now()
	runtime, err := app.NewRuntime(cfg)
	if err != nil {
		startupdiag.Log(slog.Default(), "core", "runtime_init", runtimeInitStartedAt, slog.String("result", "error"))
		return err
	}
	startupdiag.Log(slog.Default(), "core", "runtime_init", runtimeInitStartedAt, slog.String("result", "ok"))
	defer func() {
		if err := runtime.Close(); err != nil {
			slog.Warn("runtime close failed", "error", err)
		}
	}()
	server := mcp.NewServer(runtime, cfg)
	if cfg.Stdio {
		return serveStdio(ctx, server)
	}
	nexusStatus := &nexusbridge.ConnectionState{}
	serviceCtx, cancelServices := context.WithCancel(ctx)
	var bridgeWG sync.WaitGroup
	defer func() {
		// Bridge 必须先停止接收远程请求并完成 drain，再允许外层 defer 关闭 Runtime。
		cancelServices()
		bridgeWG.Wait()
	}()
	if identityErr == nil {
		artifactStore := publicartifacts.New(cfg.AgentDockHome, cfg.OAuthServerURL, cfg.Port)
		bridgeWG.Add(1)
		go func() {
			defer bridgeWG.Done()
			nexusbridge.NewClient(identity, server, runtime, artifactStore, nexusStatus).Run(serviceCtx)
		}()
	}
	runtimeRoot := strings.TrimSpace(os.Getenv("AGENTDOCK_RUNTIME_ROOT"))
	if runtimeRoot == "" {
		return httpx.Serve(serviceCtx, server, runtime, cfg)
	}

	// 桌面控制端点与 HTTP/MCP 服务共享同一生命周期；任一端点异常退出时，
	// 取消另一个端点并返回明确错误，避免后台只剩半套控制面。
	done := make(chan error, 2)
	go func() { done <- httpx.Serve(serviceCtx, server, runtime, cfg) }()
	go func() {
		done <- desktopcontrol.Serve(serviceCtx, runtimeRoot, func(controlCtx context.Context, request desktopcontrol.Request) (any, error) {
			return desktopruntime.DispatchControlRequest(
				controlCtx,
				request,
				desktopruntime.ControlRuntimeStatus{NexusConnected: nexusStatus.Connected()},
			)
		})
	}()
	err = <-done
	cancelServices()
	<-done
	return err
}
func serveStdio(ctx context.Context, server *mcp.Server) error {
	done := make(chan error, 1)
	go func() { done <- server.ServeStdio(os.Stdin, os.Stdout) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return nil
	}
}

// writeRootCommandHelp 输出顶层帮助。
// 顶层服务参数沿用 Go 单横线（启动脚本与 OS 适配层按这些名字拉起进程），
// 子命令参数是双横线；两套风格都在这里写明，但一个参数名都不改。
func writeRootCommandHelp(w io.Writer, flags *flag.FlagSet) {
	usage := []string{
		"agentdock [服务参数]",
		"agentdock --version | version [--json]",
		"agentdock update [--check|--progress-json]",
		"agentdock service <status|start|stop|restart|autostart> [--runtime-root <目录>]",
		"agentdock tunnel <status|start|stop|restart|regenerate|configure|autostart> [--runtime-root <目录>]",
		"agentdock config update --runtime-root <目录> --port <端口> --log-level <级别>",
		"agentdock component <status|install|update|uninstall> cloudflared",
		"agentdock skill bootstrap --bundle <目录>",
		"agentdock nexus pair --endpoint <URL> --code <配对码> [--name <名称>] [--agentdock-home <目录>] [--runtime-root <目录>] [--no-restart] [--json]",
		"agentdock nexus status [--json] [--agentdock-home <目录>] [--runtime-root <目录>]",
		"agentdock install --install-root <目录> [--payload-dir <目录>|--binary <文件>]",
		"agentdock uninstall --purge",
		"agentdock uninstall --install-root <目录> [--purge-config|--purge-data]",
	}
	writeCommandHelp(w, usage, flags, []helpFlagGroup{
		{title: "顶层服务参数（单横线）", names: []string{"host", "port", "log-level", "mcp-apps-mode", "stdio"}, singleDash: true},
		{title: "可选浏览器参数（顶层单横线，默认不开启）", names: []string{"browser-enabled", "browser-executable-path", "browser-cdp-url", "browser-reuse-existing-cdp"}, singleDash: true},
	}, map[string]string{
		"host":                    "<地址>",
		"port":                    "<端口>",
		"log-level":               "<级别>",
		"mcp-apps-mode":           "<模式>",
		"browser-executable-path": "<文件>",
		"browser-cdp-url":         "<URL>",
	},
		"顶层服务参数是单横线（-host、-port），子命令参数是双横线（--install-root）；两套风格已被启动脚本和 OS 适配层使用，不重命名。",
		"运行配置目录优先级：--runtime-root > AGENTDOCK_RUNTIME_ROOT > 平台默认目录。",
		"给人用的卸载入口：agentdock uninstall --purge，路径从上次安装落盘的状态读取，不需要手工传四个目录参数。",
	)
}
