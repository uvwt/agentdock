//go:build windows

package desktopruntime

import (
	"fmt"
	"strings"
	"syscall"
)

// scheduledTaskUserSID 从计划任务注册定义中取出唯一的用户主体 SID。
//
// 为什么不用 COM 的 Principal.UserId：当 Windows 计算机名与本地账户同名时，
// 计划任务程序会把该账户显示成短名，短名再按账户名解析会落到计算机/域对象
// （SidTypeDomain），得到的是永远匹配不到交互会话的 SID，最终被误判成
// "没有活动的交互会话"。注册定义里的 UserId 才是权威身份：桌面端创建任务时写 SID，
// 安装器的兼容垫片按"域\账户"限定名注册，两种形式都在这里归一化成用户 SID。
func scheduledTaskUserSID(taskXML string) (string, error) {
	task, err := parseScheduledTaskXML([]byte(taskXML))
	if err != nil {
		return "", fmt.Errorf("解析计划任务 XML 失败: %w", err)
	}

	// 计划任务必须恰好声明一个主体，且该主体不能是组：多主体、组主体或混淆声明
	// 都意味着无法确定"这条任务属于谁"，此时不能猜，只能拒绝。
	if len(task.Principals) != 1 {
		return "", fmt.Errorf("计划任务必须恰好声明一个主体，实际 %d 个", len(task.Principals))
	}
	principal := task.Principals[0]
	if len(principal.GroupIDs) != 0 {
		return "", fmt.Errorf("计划任务主体声明了组身份，不能当作可启动会话的用户")
	}
	if len(principal.UserIDs) != 1 {
		return "", fmt.Errorf("计划任务主体必须恰好声明一个用户身份，实际 %d 个", len(principal.UserIDs))
	}
	return windowsUserSID(principal.UserIDs[0])
}

// windowsUserSID 把"SID 字面量或账户名"归一化成用户 SID，并拒绝非用户身份。
//
// 两类输入都必须支持：
//   - SID 字面量：注册定义和 --expected-user-sid 直接给 SID，LookupSID 对字面量会失败；
//   - 账户名：计划任务定义里的限定名（如 COMPUTER\user）、以及 WTS 会话返回的账户名。
//
// 同名账户冲突的关键是后者：短名可能被 Windows 解析成域对象（SidTypeDomain），
// 这类结果必须拒绝，而不是像旧实现那样只看 SID 字符串。
func windowsUserSID(account string) (string, error) {
	account = strings.TrimSpace(account)
	if account == "" {
		return "", fmt.Errorf("Windows 身份为空")
	}

	if sid, err := syscall.StringToSid(account); err == nil {
		text, err := sid.String()
		if err != nil {
			return "", fmt.Errorf("规范化 SID 字面量 %q 失败: %w", account, err)
		}
		if err := requireUserSID(sid, text); err != nil {
			return "", err
		}
		return text, nil
	}

	sid, _, kind, err := syscall.LookupSID("", account)
	if err != nil {
		return "", err
	}
	text, err := sid.String()
	if err != nil {
		return "", fmt.Errorf("规范化账户 %q 的 SID 失败: %w", account, err)
	}
	if kind != syscall.SidTypeUser {
		return "", fmt.Errorf("Windows 身份 %q 解析成 SID %s，SID 类型 %d 不是用户账户；同名计算机与账户会让短名落到域对象", account, text, kind)
	}
	return text, nil
}

// requireUserSID 校验 SID 字面量的类型。
//
// 本地无法映射时（域账户离线、DC 不可达、账户已删除）保留该 SID：它是注册定义给出的
// 权威身份，后续的预期 SID 比对与会话匹配仍会约束它；只有明确判定为非用户类型才拒绝，
// 避免因为一次目录查询失败就把合法的域用户判死。
func requireUserSID(sid *syscall.SID, text string) error {
	_, _, kind, err := sid.LookupAccount("")
	if err != nil {
		return nil
	}
	if kind != syscall.SidTypeUser {
		return fmt.Errorf("SID %s 的类型是 %d，不是用户账户", text, kind)
	}
	return nil
}
