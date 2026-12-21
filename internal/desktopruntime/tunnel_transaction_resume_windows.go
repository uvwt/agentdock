//go:build windows

package desktopruntime

import (
	"context"

	"github.com/uvwt/agentdock/internal/fs/processlock"
)

// ResumeWindowsTunnelAfterTransaction 在安装/更新事务提交或回滚、active generation
// 已经落盘之后恢复 Named Tunnel 的监督进程。
//
// 它只恢复进程，绝不改写用户的运行意图：手动停止（stopped）和关闭开机自启（disabled）
// 都保持关闭，只有 enabled 才真的拉起 supervisor。恢复和用户点停止共用隧道操作锁，
// 后到的那个看到的一定是对方完成后的状态，所以事务收尾不会把刚被停下的隧道又打开，
// 也不能借用「手动启动」入口（那条路径本来就把 stopped 恢复成 enabled）。
func ResumeWindowsTunnelAfterTransaction(ctx context.Context, runtimeRoot string) error {
	resume := transactionTunnelResume{launch: launchCloudflared}
	return resume.resume(ctx, runtimeRoot)
}

// transactionTunnelResume 把「判断意图」和「拉起 supervisor」分开，测试可以直接替换
// 拉起动作，验证事务收尾只在意图允许时恢复隧道。
type transactionTunnelResume struct {
	launch func(tunnelRuntime) error
}

func (resume transactionTunnelResume) resume(ctx context.Context, runtimeRoot string) error {
	lease, err := processlock.Acquire(ctx, tunnelOperationLockPath(runtimeRoot))
	if err != nil {
		return err
	}
	defer lease.Release()
	runtime, err := loadTunnelRuntime(ctx, runtimeRoot)
	if err != nil {
		return err
	}
	if runtime.mode == "none" {
		return nil
	}
	if runtime.mode == "named" {
		// 意图文件缺失时 namedTunnelIntent 会只读地回退到旧版 Run 启动项；
		// 迁移仍然留给事务空闲后的 Core 恢复循环，不在这里落盘。
		intent, err := namedTunnelIntent(runtime)
		if err != nil {
			return err
		}
		if intent != tunnelRunEnabled {
			return nil
		}
	}
	return resume.launch(runtime)
}
