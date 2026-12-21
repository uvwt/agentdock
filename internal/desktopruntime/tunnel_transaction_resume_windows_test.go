//go:build windows

package desktopruntime

import (
	"os"
	"path/filepath"
	"testing"
)

// 升级/回滚事务收尾恢复 Named Tunnel 时只能按当前运行意图拉起进程：
// enabled 才恢复，手动停止（stopped）和关闭开机自启（disabled）都保持关闭，
// 而且恢复动作本身不能改写意图文件。
func TestTransactionResumeRespectsNamedTunnelIntent(t *testing.T) {
	for _, test := range []struct {
		name       string
		intent     string
		wantLaunch bool
	}{
		{name: "enabled", intent: tunnelRunEnabled, wantLaunch: true},
		{name: "stopped_during_transaction", intent: tunnelRunStopped},
		{name: "disabled", intent: tunnelRunDisabled},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, _, runtime := namedTunnelReviewFixture(t, 28901)
			if err := writeNamedTunnelIntent(runtime, test.intent); err != nil {
				t.Fatal(err)
			}

			launches := 0
			resume := transactionTunnelResume{launch: func(tunnelRuntime) error {
				launches++
				return nil
			}}
			if err := resume.resume(t.Context(), root); err != nil {
				t.Fatal(err)
			}
			if launches != 0 && launches != 1 {
				t.Fatalf("恢复动作被调用了 %d 次，期望最多一次", launches)
			}
			if launched := launches == 1; launched != test.wantLaunch {
				t.Fatalf("意图 %q 的恢复结果 = launched=%v，期望 %v", test.intent, launched, test.wantLaunch)
			}
			intent, err := readNamedTunnelIntent(runtime)
			if err != nil {
				t.Fatal(err)
			}
			if intent != test.intent {
				t.Fatalf("恢复动作改写了运行意图: %q -> %q", test.intent, intent)
			}
			if enabled, err := tunnelAutostartEnabled(runtime); err != nil {
				t.Fatal(err)
			} else if enabled != (test.intent == tunnelRunEnabled) {
				t.Fatalf("开机自启状态 = %v，意图 %q", enabled, test.intent)
			}
		})
	}
}

// 事务还没提交时隧道只是被临时停下，恢复动作要能拉起它；而 Quick Tunnel 没有意图文件，
// 保持既有的"事务收尾即恢复"行为。
func TestTransactionResumeKeepsQuickTunnelRecovery(t *testing.T) {
	root, _, _ := namedTunnelReviewFixture(t, 28902)
	if err := os.WriteFile(filepath.Join(root, "cloudflared-mode.txt"), []byte("quick\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	launches := 0
	resume := transactionTunnelResume{launch: func(tunnelRuntime) error {
		launches++
		return nil
	}}
	if err := resume.resume(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	if launches != 1 {
		t.Fatalf("Quick Tunnel 事务收尾恢复次数 = %d，期望 1", launches)
	}
	if _, err := os.Stat(namedTunnelIntentPath(root)); !os.IsNotExist(err) {
		t.Fatalf("Quick Tunnel 恢复不应写 Named 意图: %v", err)
	}
}
