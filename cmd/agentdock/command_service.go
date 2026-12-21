package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/uvwt/agentdock/internal/desktopruntime"
	"github.com/uvwt/agentdock/internal/startupdiag"
)

func runServiceCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "launch-core" {
		launchStartedAt := time.Now()
		flags := flag.NewFlagSet("agentdock service launch-core", flag.ContinueOnError)
		flags.SetOutput(stderr)
		runtimeRoot := flags.String("runtime-root", desktopruntime.DefaultRuntimeRoot(), "AgentDock 运行配置目录")
		if wantsHelp(args[1:]) {
			writeCommandHelp(stdout, []string{"agentdock service launch-core [--runtime-root <目录>]"}, flags,
				[]helpFlagGroup{{title: helpMainGroup, names: []string{"runtime-root"}}},
				map[string]string{"runtime-root": "<目录>"},
				"launch-core 是桌面安装内部入口，由启动器调用，普通用户不需要直接执行。",
				"运行配置目录优先级：--runtime-root > AGENTDOCK_RUNTIME_ROOT > 平台默认目录。",
			)
			return nil
		}
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || strings.TrimSpace(*runtimeRoot) == "" {
			return errors.New("无法确定 AgentDock 运行配置目录；请设置 AGENTDOCK_RUNTIME_ROOT 或使用 agentdock service launch-core --runtime-root <目录>")
		}
		// launch-core 是桌面安装内部入口：先接管受限轮转日志，再恢复配置与 DPAPI 凭据，
		// 最后在当前进程直接运行服务，避免平台启动器长期参与日志写入和运行链路。
		logOutput, err := desktopruntime.OpenCoreLog(*runtimeRoot)
		if err != nil {
			return err
		}
		if logOutput != nil {
			defer logOutput.Close()
			stderr = logOutput
		}
		startupLogger := slog.New(slog.NewJSONHandler(stderr, nil))
		startupdiag.Log(startupLogger, "core", "entry", launchStartedAt)

		prepareStartedAt := time.Now()
		if err := desktopruntime.PrepareCoreEnvironment(*runtimeRoot); err != nil {
			startupdiag.Log(startupLogger, "core", "prepare_core_environment", prepareStartedAt, slog.String("result", "error"))
			if logOutput != nil {
				fmt.Fprintf(stderr, "agentdock: %v\n", err)
			}
			return err
		}
		startupdiag.Log(startupLogger, "core", "prepare_core_environment", prepareStartedAt, slog.String("result", "ok"))
		watchCtx, stopWatch := context.WithCancel(ctx)
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			desktopruntime.WatchNamedTunnel(watchCtx, *runtimeRoot, startupLogger)
		}()
		defer func() { stopWatch(); <-watchDone }()
		err = runServer(ctx, nil, stderr, stderr)
		if err != nil && logOutput != nil {
			fmt.Fprintf(stderr, "agentdock: %v\n", err)
		}
		return err
	}
	return desktopruntime.RunServiceCommand(ctx, args, stdout, stderr)
}
