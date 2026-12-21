//go:build windows

package desktopruntime

import (
	"context"
	"errors"
	"testing"
	"time"
)

// quick supervisor 在 cloudflared 活着时阻塞在 Wait 上，没有 named 模式的监控循环。
// 停止请求必须能让这一轮尽快结束，否则 stopTunnel 等「启动进程退出」会一直等到
// 10s 超时（CI Windows 安装器用例里的 Tunnel supervisor 启动进程未在 10s 内退出）。
func TestQuickTunnelRoundEndsWhenStopRequested(t *testing.T) {
	root := t.TempDir()
	guard, err := acquireTunnelSupervisor(root)
	if err != nil {
		t.Fatal(err)
	}
	if guard == nil {
		t.Fatal("期待拿到单实例 guard")
	}
	defer guard.Close()

	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runQuickTunnelRound(t.Context(), guard.stopRequested, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-started
	if err := signalTunnelSupervisorStop(root); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("停止请求应取消本轮上下文，得到 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("停止请求发出后 quick 轮次 3s 内没有结束")
	}
}

// 没有停止请求时观察者不能打断正常的一轮，轮次结束后也不能留下阻塞的观察协程。
func TestQuickTunnelRoundKeepsRunContextAliveWithoutStop(t *testing.T) {
	root := t.TempDir()
	guard, err := acquireTunnelSupervisor(root)
	if err != nil {
		t.Fatal(err)
	}
	if guard == nil {
		t.Fatal("期待拿到单实例 guard")
	}
	defer guard.Close()

	finished := make(chan error, 1)
	go func() {
		finished <- runQuickTunnelRound(t.Context(), guard.stopRequested, func(ctx context.Context) error {
			time.Sleep(600 * time.Millisecond)
			return ctx.Err()
		})
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("没有停止请求时不应取消本轮: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("quick 轮次没有在预期时间内返回")
	}
}
