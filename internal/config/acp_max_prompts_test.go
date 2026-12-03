package config

import (
	"os"
	"strings"
	"testing"
)

// enableACPForTest 启用 ACP 并提供一个合法的自定义 Profile，让测试只关注并发上限。
func enableACPForTest(t *testing.T) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTDOCK_ACP_ENABLED", "true")
	t.Setenv("AGENTDOCK_ACP_AGENT", "custom")
	t.Setenv("AGENTDOCK_ACP_COMMAND", executable)
}

func TestFromEnv_未设置ACP并发上限时默认为5(t *testing.T) {
	enableACPForTest(t)
	t.Setenv("AGENTDOCK_ACP_MAX_CONCURRENT_PROMPTS", "")

	cfg, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ACPMaxPrompts != 5 {
		t.Fatalf("未设置环境变量时 ACPMaxPrompts = %d，期望 5", cfg.ACPMaxPrompts)
	}
}

func TestFromEnv_ACP并发上限合法边界可以启动(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{raw: "1", want: 1},
		{raw: "5", want: 5},
		{raw: "8", want: 8},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			enableACPForTest(t)
			t.Setenv("AGENTDOCK_ACP_MAX_CONCURRENT_PROMPTS", tc.raw)

			cfg, err := FromEnv()
			if err != nil {
				t.Fatalf("边界值 %s 应该合法: %v", tc.raw, err)
			}
			cfg.AgentDockHome = t.TempDir()
			cfg.AgentDockDefaultDir = t.TempDir()
			if err := cfg.Normalize(); err != nil {
				t.Fatalf("边界值 %s Normalize 失败: %v", tc.raw, err)
			}
			if cfg.ACPMaxPrompts != tc.want {
				t.Fatalf("ACPMaxPrompts = %d，期望 %d", cfg.ACPMaxPrompts, tc.want)
			}
		})
	}
}

func TestFromEnv_ACP并发上限越界或非数字时启动失败(t *testing.T) {
	// 0 必须报错，而不是被 Normalize 当成「未设置」静默回填默认值。
	for _, value := range []string{"0", "9", "11", "-1", "abc", "2.5"} {
		t.Run(value, func(t *testing.T) {
			enableACPForTest(t)
			t.Setenv("AGENTDOCK_ACP_MAX_CONCURRENT_PROMPTS", value)

			_, err := FromEnv()
			if err == nil {
				t.Fatalf("非法并发上限 %q 被接受", value)
			}
			if !strings.Contains(err.Error(), "AGENTDOCK_ACP_MAX_CONCURRENT_PROMPTS") {
				t.Fatalf("错误缺少环境变量名定位信息: %v", err)
			}
		})
	}
}

func TestValidACPMaxPrompts_范围为1到8(t *testing.T) {
	for value, want := range map[int]bool{-1: false, 0: false, 1: true, 5: true, 8: true, 9: false, 11: false} {
		if got := ValidACPMaxPrompts(value); got != want {
			t.Fatalf("ValidACPMaxPrompts(%d) = %v，期望 %v", value, got, want)
		}
	}
}
