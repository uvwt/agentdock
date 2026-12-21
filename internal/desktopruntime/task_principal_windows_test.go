//go:build windows

package desktopruntime

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// currentUserAccount 返回当前进程用户的"域\账户"限定名，用于验证限定名解析路径。
func currentUserAccount(t *testing.T) (string, string) {
	t.Helper()

	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("读取当前进程用户失败: %v", err)
	}
	account, domain, _, err := user.User.Sid.LookupAccount("")
	if err != nil {
		t.Fatalf("反查当前用户账户名失败: %v", err)
	}
	return domain + `\` + account, user.User.Sid.String()
}

// 计划任务主体身份的解析必须只在身份确实是用户时成立。
// 同名账户机器上，任务主体短名会被 Windows 解析成计算机/域对象（SidTypeDomain），
// 这类 SID 永远匹配不到任何交互会话，必须在这里拦下，而不是流到会话筛选阶段。
func TestWindowsUserSID拒绝非用户身份(t *testing.T) {
	host, err := os.Hostname()
	if err != nil {
		t.Fatalf("读取机器名失败: %v", err)
	}
	qualifiedSelf, selfSID := currentUserAccount(t)

	cases := []struct {
		name       string
		account    string
		wantSID    string
		wantReject bool
	}{
		// 机器名本身解析出的是域对象 SID（类型 3），正是同名账户冲突里出现的形态。
		{name: "机器名解析成域对象", account: host, wantReject: true},
		{name: "BUILTIN 域标记", account: "BUILTIN", wantReject: true},
		{name: "服务账户不是用户", account: `NT AUTHORITY\SYSTEM`, wantReject: true},
		{name: "组账户名不是用户", account: `BUILTIN\Administrators`, wantReject: true},
		{name: "服务账户的 SID 字面量", account: "S-1-5-18", wantReject: true},
		{name: "组 SID 字面量", account: "S-1-5-32-544", wantReject: true},
		// 合法限定账户名必须继续可用：安装器的兼容垫片就是按限定名注册任务主体。
		{name: "限定账户名", account: qualifiedSelf, wantSID: selfSID},
		// 注册定义里直接写 SID 是常态（桌面端注册路径），必须继续支持。
		{name: "用户 SID 字面量", account: selfSID, wantSID: selfSID},
		{name: "空身份", account: "   ", wantReject: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := windowsUserSID(tc.account)
			if tc.wantReject {
				if err == nil {
					t.Fatalf("身份 %q 不应被当成用户，实际解析成 %s", tc.account, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("身份 %q 应该可解析为用户 SID，实际报错: %v", tc.account, err)
			}
			if !strings.EqualFold(got, tc.wantSID) {
				t.Fatalf("身份 %q 解析成 %s，期望 %s", tc.account, got, tc.wantSID)
			}
		})
	}
}

// 注册定义是主体身份的权威来源：桌面端把 SID 写进 UserId，安装器的兼容垫片写
// "域\账户"限定名。这条链路必须两种形态都能解析，且对任何歧义形态拒绝而不是猜。
func TestScheduledTaskUserSID从注册定义解析唯一用户主体(t *testing.T) {
	host, err := os.Hostname()
	if err != nil {
		t.Fatalf("读取机器名失败: %v", err)
	}
	qualifiedSelf, selfSID := currentUserAccount(t)

	taskXML := func(principals string) string {
		return `<?xml version="1.0" encoding="UTF-16"?>` +
			`<Task xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">` +
			`<Principals>` + principals + `</Principals>` +
			`<Settings><Enabled>true</Enabled></Settings></Task>`
	}

	accepted := []struct {
		name       string
		principals string
		wantSID    string
	}{
		{
			name:       "桌面端注册的 SID 主体",
			principals: `<Principal id="Author"><UserId>` + selfSID + `</UserId><LogonType>InteractiveToken</LogonType></Principal>`,
			wantSID:    selfSID,
		},
		{
			name:       "安装器垫片的限定账户名主体",
			principals: `<Principal id="Author"><UserId>` + qualifiedSelf + `</UserId><LogonType>InteractiveToken</LogonType></Principal>`,
			wantSID:    selfSID,
		},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			got, err := scheduledTaskUserSID(taskXML(tc.principals))
			if err != nil {
				t.Fatalf("注册定义 %s 应该解析成功，实际报错: %v", tc.name, err)
			}
			if !strings.EqualFold(got, tc.wantSID) {
				t.Fatalf("注册定义解析成 %s，期望 %s", got, tc.wantSID)
			}
		})
	}

	// 每一种拒绝场景都对应"无法确定这条任务属于哪个用户"，此时必须失败而不是回落到猜。
	rejected := []struct {
		name       string
		principals string
	}{
		{name: "没有主体", principals: ``},
		{
			name:       "多个主体",
			principals: `<Principal><UserId>` + selfSID + `</UserId></Principal><Principal><UserId>` + selfSID + `</UserId></Principal>`,
		},
		{
			name:       "组主体",
			principals: `<Principal><GroupId>S-1-5-32-544</GroupId></Principal>`,
		},
		{
			name:       "同一主体声明多个用户",
			principals: `<Principal><UserId>` + selfSID + `</UserId><UserId>` + selfSID + `</UserId></Principal>`,
		},
		{
			name:       "用户与组混写",
			principals: `<Principal><UserId>` + selfSID + `</UserId><GroupId>S-1-5-32-544</GroupId></Principal>`,
		},
		{name: "空用户身份", principals: `<Principal><UserId></UserId></Principal>`},
		{
			// 同名计算机与账户冲突时，短名会被解析成域对象；注册定义里出现这种身份同样不可用。
			name:       "主体写成机器名",
			principals: `<Principal><UserId>` + host + `</UserId></Principal>`,
		},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := scheduledTaskUserSID(taskXML(tc.principals)); err == nil {
				t.Fatalf("应当拒绝该注册定义，实际解析成 %s", got)
			}
		})
	}

	t.Run("根元素不是计划任务", func(t *testing.T) {
		if _, err := scheduledTaskUserSID(`<NotATask/>`); err == nil {
			t.Fatal("根元素不是 Task 时必须拒绝")
		}
	})
	t.Run("注册定义为空", func(t *testing.T) {
		if _, err := scheduledTaskUserSID("   "); err == nil {
			t.Fatal("注册定义为空时必须拒绝")
		}
	})
}

// 会话筛选本身不接受替代方案：拿域对象 SID 去匹配活动会话时，必须继续报
// "没有活动的交互会话"，而不是退回当前会话。这正是 #286 的可见症状，
// 修复把它挡在身份解析阶段，而不是在这里放宽匹配。
func TestSelectInteractiveTaskSessionID不替代当前会话(t *testing.T) {
	_, selfSID := currentUserAccount(t)

	// 同名冲突里被误认成任务用户的域对象 SID（机器名解析结果）。
	domainSID := "S-1-5-21-2577405662-3195714697-3035148472"

	sessions := []InteractiveSession{
		{SessionID: 3, State: wtsActiveSession, UserSID: selfSID},
	}
	_, err := SelectInteractiveTaskSessionID(sessions, strings.ToUpper(domainSID), 3, selfSID, noConsoleSessionID)
	if err == nil || !strings.Contains(err.Error(), "No active interactive Windows session was found") {
		t.Fatalf("域对象 SID 不应匹配到任何会话，实际错误: %v", err)
	}
}
