package installer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/uvwt/agentdock/internal/envstore"
	"github.com/uvwt/agentdock/internal/updateengine"
)

// UninstallTargets 是从落盘的安装事务里恢复出来的卸载目标。
// 这些值只来自安装时写下的状态，缺任何一项都返回错误，不按默认目录猜。
type UninstallTargets struct {
	StateRoot           string
	TransactionID       string
	InstallRoot         string
	RuntimeRoot         string
	AgentDockHome       string
	AgentDockDefaultDir string
}

// SameInstallPath 暴露安装路径比较规则：Windows 大小写不敏感，其余平台逐字节。
func SameInstallPath(left, right string) bool {
	return sameInstallPath(left, right)
}

// UninstallStateCandidates 返回可能保存安装状态的目录。
// 先取 agentdock 可执行文件所在目录及近几层祖先（覆盖 <root>/bin/agentdock
// 和 <root>/agentdock 两种布局），再追加平台默认安装目录。
// 候选只用来“找到安装状态”，命中后仍以状态里记录的目录为准。
func UninstallStateCandidates(executablePath string) []string {
	candidates := make([]string, 0, 6)
	if executable := strings.TrimSpace(executablePath); executable != "" {
		current := filepath.Dir(filepath.Clean(executable))
		for depth := 0; depth < 4; depth++ {
			candidates = append(candidates, current)
			parent := filepath.Dir(current)
			if parent == current {
				break
			}
			current = parent
		}
	}
	if defaults := defaultInstallRoots(); len(defaults) > 0 {
		candidates = append(candidates, defaults...)
	}
	return dedupePaths(candidates)
}

// defaultInstallRoots 返回各平台安装脚本使用的默认安装目录。
func defaultInstallRoots() []string {
	switch runtime.GOOS {
	case "linux":
		return []string{"/opt/agentdock"}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			return []string{filepath.Join(home, ".local", "bin")}
		}
	case "windows":
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			return []string{filepath.Join(local, "AgentDock", "bin")}
		}
	}
	return nil
}

// dedupePaths 去重并保持顺序，避免同一目录在候选里出现两次。
func dedupePaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	result := make([]string, 0, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		clean := filepath.Clean(path)
		if runtime.GOOS == "windows" {
			clean = strings.ToLower(clean)
		}
		if seen[clean] {
			continue
		}
		seen[clean] = true
		result = append(result, filepath.Clean(path))
	}
	return result
}

// HasInstallState 报告目录下是否落了安装事务或结果文件。
func HasInstallState(stateRoot string) bool {
	stateRoot = strings.TrimSpace(stateRoot)
	if stateRoot == "" {
		return false
	}
	for _, path := range []string{
		filepath.Join(stateRoot, "install", "transaction.json"),
		filepath.Join(stateRoot, "install", "result.json"),
	} {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	return false
}

// DiscoverUninstallStateRoot 在候选目录里挑出唯一带安装状态的目录。
// 一个都没命中、或命中多个，都直接报错，让调用方显式传 --install-root，
// 而不是在“看起来像”的目录上执行递归删除。
func DiscoverUninstallStateRoot(candidates []string) (string, error) {
	checked := dedupePaths(candidates)
	matches := make([]string, 0, len(checked))
	for _, candidate := range checked {
		if HasInstallState(candidate) {
			matches = append(matches, candidate)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("找不到可卸载的安装状态（已检查 %s）；请显式传 --install-root <目录>", strings.Join(checked, "、"))
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("发现多个安装状态（%s）；请显式传 --install-root <目录> 指定要卸载的安装", strings.Join(matches, "、"))
	}
}

// ResolveUninstallTargets 读取已提交的安装事务，恢复卸载需要的全部目录。
// 事务不是已提交安装、或缺关键目录时明确报错并要求显式传参。
func ResolveUninstallTargets(stateRoot string) (UninstallTargets, error) {
	stateRoot = strings.TrimSpace(stateRoot)
	if stateRoot == "" {
		return UninstallTargets{}, errors.New("安装状态目录为空；请显式传 --install-root <目录>")
	}
	store, err := NewStore(stateRoot)
	if err != nil {
		return UninstallTargets{}, err
	}
	transaction, err := store.ReadTransaction()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return UninstallTargets{}, fmt.Errorf("读不到已落盘的安装状态：%s；请显式传 --install-root <目录>", store.TransactionPath())
		}
		return UninstallTargets{}, fmt.Errorf("读取安装状态失败：%w", err)
	}
	switch transaction.Action {
	case ActionInstall, ActionRepair, ActionCommit:
	default:
		return UninstallTargets{}, fmt.Errorf(
			"最近一次事务是 %s（%s），不是已提交的安装；没有可卸载的安装状态",
			transaction.Action, transaction.State,
		)
	}
	if transaction.State != updateengine.StateCommitted {
		return UninstallTargets{}, fmt.Errorf(
			"最近一次安装事务状态是 %s，不是 committed；请先修复安装或用完整的目录参数手工卸载",
			transaction.State,
		)
	}

	targets := UninstallTargets{
		StateRoot:           store.Root(),
		TransactionID:       transaction.TransactionID,
		InstallRoot:         strings.TrimSpace(transaction.InstallRoot),
		RuntimeRoot:         strings.TrimSpace(transaction.RuntimeRoot),
		AgentDockHome:       strings.TrimSpace(transaction.AgentDockHome),
		AgentDockDefaultDir: strings.TrimSpace(transaction.AgentDockDefaultDir),
	}
	if targets.InstallRoot == "" {
		return UninstallTargets{}, errors.New("已提交的安装状态里没有 install-root，无法确定删除目标；请显式传 --install-root <目录>")
	}
	if targets.RuntimeRoot == "" {
		targets.RuntimeRoot = targets.InstallRoot
	}
	if targets.AgentDockHome == "" || targets.AgentDockDefaultDir == "" {
		// 老版本事务可能没有记录用户数据目录，退回读运行目录里落盘的 agentdock.env。
		if env, err := envstore.ParseFile(filepath.Join(targets.RuntimeRoot, "agentdock.env")); err == nil {
			if targets.AgentDockHome == "" {
				targets.AgentDockHome = strings.TrimSpace(env["AGENTDOCK_HOME"])
			}
			if targets.AgentDockDefaultDir == "" {
				targets.AgentDockDefaultDir = strings.TrimSpace(env["AGENTDOCK_DEFAULT_DIR"])
			}
		}
	}
	if targets.AgentDockHome == "" || targets.AgentDockDefaultDir == "" {
		return UninstallTargets{}, errors.New("已提交的安装状态里没有 AGENTDOCK_HOME / 默认工作目录，无法确定要清理的用户目录；请显式传 --agentdock-home <目录> 与 --agentdock-default-dir <目录>")
	}
	return targets, nil
}
