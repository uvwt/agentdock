//go:build windows

package desktopruntime

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
)

// identityErrorKind 是主体身份失败的原因分类。上层据此给出人能看懂的具体理由，
// 测试也按分类断言，避免把"名字有歧义"和"这个名字根本不是用户"混成同一句话。
type identityErrorKind string

const (
	identityKindEmpty        identityErrorKind = "empty-identity"
	identityKindMalformed    identityErrorKind = "malformed-task-xml"
	identityKindPrincipal    identityErrorKind = "principal-shape"
	identityKindUnresolvable identityErrorKind = "unresolvable-account"
	identityKindNotUser      identityErrorKind = "not-a-user-account"
	identityKindAmbiguous    identityErrorKind = "ambiguous-account-name"
	identityKindMismatch     identityErrorKind = "identity-mismatch"
	identityKindInvalid      identityErrorKind = "invalid-sid"
)

// SID 类型常量。syscall 只导出了 SidTypeUser，其余类型在这里补齐，
// 目的是能说清"这个名字落到了什么对象"，而不是笼统地报解析失败。
const (
	sidTypeUser           = syscall.SidTypeUser
	sidTypeGroup          = 2
	sidTypeDomain         = 3
	sidTypeAlias          = 4
	sidTypeWellKnownGroup = 5
	sidTypeDeletedAccount = 6
	sidTypeInvalid        = 7
	sidTypeUnknown        = 8
	sidTypeComputer       = 9
)

// IdentityError 携带分类、原始身份字符串与可读原因。
type IdentityError struct {
	Kind     identityErrorKind
	Identity string
	Detail   string
}

func (e *IdentityError) Error() string {
	if e.Identity == "" {
		return e.Detail
	}
	return fmt.Sprintf("%s（身份 %q）", e.Detail, e.Identity)
}

func newIdentityError(kind identityErrorKind, identity, format string, args ...any) *IdentityError {
	return &IdentityError{Kind: kind, Identity: identity, Detail: fmt.Sprintf(format, args...)}
}

// identityErrorKindOf 取出错误分类；不是身份错误时返回空串。
func identityErrorKindOf(err error) identityErrorKind {
	var target *IdentityError
	if errors.As(err, &target) {
		return target.Kind
	}
	return ""
}

// describeSIDType 把 SID 类型翻译成人能看懂的对象种类。
func describeSIDType(kind uint32) string {
	switch kind {
	case sidTypeUser:
		return "用户账户"
	case sidTypeGroup:
		return "组账户"
	case sidTypeDomain:
		return "域或计算机账户对象"
	case sidTypeAlias:
		return "本地组"
	case sidTypeWellKnownGroup:
		return "内置服务账户或内置组"
	case sidTypeDeletedAccount:
		return "已删除的账户"
	case sidTypeInvalid:
		return "无效 SID"
	case sidTypeUnknown:
		return "无法识别类型的身份"
	case sidTypeComputer:
		return "计算机账户"
	default:
		return fmt.Sprintf("未识别的身份类型 %d", kind)
	}
}

// accountLookup 是一次账户名解析结果。
type accountLookup struct {
	SID    string
	Domain string
	Kind   uint32
}

// accountDirectory 抽象账户查询入口：生产走真实 Windows API，测试注入确定性夹具，
// 这样同名冲突、域/组对象这类场景不需要建账户或改机器名也能覆盖。
type accountDirectory struct {
	// hostname 返回本机计算机名，用于"按本机解析"的第二路比对。
	hostname func() (string, error)
	// lookupAccount 按 systemName 解析账户名；systemName 为空表示走系统默认顺序
	//（域优先、本机兜底），也就是同名冲突真正发生的那条路径。
	lookupAccount func(systemName, account string) (accountLookup, error)
}

// windowsAccountDirectory 是生产环境的账户查询实现。
var windowsAccountDirectory = accountDirectory{
	hostname: os.Hostname,
	lookupAccount: func(systemName, account string) (accountLookup, error) {
		sid, domain, kind, err := syscall.LookupSID(systemName, account)
		if err != nil {
			return accountLookup{}, err
		}
		text, err := sid.String()
		if err != nil {
			return accountLookup{}, err
		}
		return accountLookup{SID: text, Domain: domain, Kind: uint32(kind)}, nil
	},
}

// scheduledTaskUserSID 从计划任务注册定义中取出唯一的用户主体 SID。
//
// 为什么不用 COM 的 Principal.UserId：当 Windows 计算机名与本地账户同名时，
// 计划任务程序会把该账户显示成短名，短名再按账户名解析会落到计算机/域对象
// （SidTypeDomain），得到的是永远匹配不到交互会话的 SID，最终被误判成
// "没有活动的交互会话"。注册定义里的 UserId 才是权威身份：桌面端创建任务时写 SID，
// 安装器的兼容垫片按"域\账户"限定名注册，两种形式都在这里归一化成用户 SID。
func scheduledTaskUserSID(taskXML string) (string, error) {
	return scheduledTaskUserSIDWithDirectory(taskXML, windowsAccountDirectory)
}

func scheduledTaskUserSIDWithDirectory(taskXML string, directory accountDirectory) (string, error) {
	task, err := parseScheduledTaskXML([]byte(taskXML))
	if err != nil {
		return "", newIdentityError(identityKindMalformed, "", "解析计划任务 XML 失败: %v", err)
	}

	// 计划任务必须恰好声明一个主体，且该主体不能是组：多主体、组主体或混淆声明
	// 都意味着无法确定"这条任务属于谁"，此时不能猜，只能拒绝。
	if len(task.Principals) != 1 {
		return "", newIdentityError(identityKindPrincipal, "", "计划任务必须恰好声明一个主体，实际 %d 个", len(task.Principals))
	}
	principal := task.Principals[0]
	if len(principal.GroupIDs) != 0 {
		return "", newIdentityError(identityKindPrincipal, "", "计划任务主体声明了组身份，不能当作可启动会话的用户")
	}
	if len(principal.UserIDs) != 1 {
		return "", newIdentityError(identityKindPrincipal, "", "计划任务主体必须恰好声明一个用户身份，实际 %d 个", len(principal.UserIDs))
	}
	return resolveWindowsUserSIDWithDirectory(principal.UserIDs[0], directory)
}

// windowsUserSID 把"SID 字面量或账户名"归一化成用户 SID，并拒绝非用户身份。
//
// 两类输入都必须支持：
//   - SID 字面量：注册定义和 --expected-user-sid 直接给 SID，这是权威身份，直判类型；
//   - 账户名：计划任务定义里的限定名（如 COMPUTER\user）、以及 WTS 会话返回的账户名。
//
// 同名账户冲突的关键是后者：短名可能被 Windows 解析成域对象（SidTypeDomain），
// 或在本机与域上各有一个候选，这类结果必须拒绝，而不是像旧实现那样只看 SID 字符串。
func windowsUserSID(account string) (string, error) {
	return resolveWindowsUserSIDWithDirectory(account, windowsAccountDirectory)
}

func resolveWindowsUserSIDWithDirectory(account string, directory accountDirectory) (string, error) {
	account = strings.TrimSpace(account)
	if account == "" {
		return "", newIdentityError(identityKindEmpty, "", "Windows 身份为空")
	}

	// SID 字面量：权威身份直接判定类型，只有明确是非用户类型才拒绝。
	if sid, err := syscall.StringToSid(account); err == nil {
		text, err := sid.String()
		if err != nil {
			return "", newIdentityError(identityKindInvalid, account, "规范化 SID 字面量失败: %v", err)
		}
		if err := requireUserSID(sid, text); err != nil {
			return "", err
		}
		return text, nil
	}

	return resolveUserNameIdentity(account, directory)
}

// resolveUserNameIdentity 解析账户名形式的主体身份。
//
// 关键要求：账户名（尤其是去掉 COMPUTER\ 前缀的短名）不能被 LookupSID 的第一次结果
// 直接采信。同名账户机器上，这个短名可能同时指向本机用户、计算机账户或域对象，
// 默认解析顺序挑中的那一个未必是任务真正属于的用户。因此必须：
//  1. 默认解析结果必须是用户账户，域/组/服务对象一律拒绝；
//  2. 再显式按本机计算机名解析同一名字：只要拿到不同的 SID，就说明这个名字有多个候选，
//     直接拒绝并让用户改用 SID 或限定名注册；
//  3. 名字恰好等于本机计算机名且本机计算机账户存在时，短名同时指向计算机与用户，拒绝。
func resolveUserNameIdentity(account string, directory accountDirectory) (string, error) {
	primary, err := directory.lookupAccount("", account)
	if err != nil {
		return "", newIdentityError(identityKindUnresolvable, account, "无法在域或本机解析该账户名: %v", err)
	}
	if primary.Kind != sidTypeUser {
		return "", newIdentityError(identityKindNotUser, account,
			"该账户名解析成 SID %s（%s，类型 %d，%s），不是用户账户；同名计算机账户与本地账户会让短名落到域对象",
			primary.SID, primary.Domain, primary.Kind, describeSIDType(primary.Kind))
	}

	// 名字带反斜杠（域\账户 或 计算机\账户）时已显式限定，不再按本机重解析。
	if strings.Contains(account, `\`) {
		return primary.SID, nil
	}

	host, err := directory.hostname()
	if err != nil {
		return "", newIdentityError(identityKindUnresolvable, account, "读取本机计算机名失败，无法确认账户名唯一性: %v", err)
	}

	if local, err := directory.lookupAccount(host, account); err == nil {
		if local.Kind != sidTypeUser {
			return "", newIdentityError(identityKindAmbiguous, account,
				"这个短名按本机解析成 SID %s（%s，%s），按默认顺序解析成用户 SID %s（%s）；名字同时指向两类对象，无法确定任务主体，请改用 SID 或\"计算机\\账户\"限定名注册",
				local.SID, local.Domain, describeSIDType(local.Kind), primary.SID, primary.Domain)
		}
		if !strings.EqualFold(local.SID, primary.SID) {
			return "", newIdentityError(identityKindAmbiguous, account,
				"这个短名有多个候选身份：默认顺序解析成 SID %s（%s），按本机 %q 解析成 SID %s（%s）；无法确定任务主体，请改用 SID 或\"域\\账户\"限定名注册",
				primary.SID, primary.Domain, host, local.SID, local.Domain)
		}
	}

	// 本机计算机名本身也会作为域对象参与解析：名字与计算机同名时，裸账户名同时在
	// 计算机账户和本地用户账户之间摇摆，即使当前恰好解析到用户也不能当作确定身份。
	if strings.EqualFold(account, host) {
		return "", newIdentityError(identityKindAmbiguous, account,
			"该短名与本机计算机名 %q 完全相同，同时是计算机账户和本地用户账户的名字，裸短名无法区分；请改用 SID 或\"域\\账户\"限定名注册", host)
	}

	return primary.SID, nil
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
	if kind != sidTypeUser {
		return newIdentityError(identityKindNotUser, text, "SID %s 的类型是 %d（%s），不是用户账户", text, kind, describeSIDType(kind))
	}
	return nil
}

// compareTaskUserIdentity 校验注册定义里的主体与预期身份是否一致。
//
// 预期身份来自 --expected-user-sid（托盘、自更新与安装器都会传）：它把"任务是给谁注册的"
// 固定下来，短名解析即使侥幸落到另一个用户也会在这里被拦下。
func compareTaskUserIdentity(taskName, taskSID, expectedUserSID string) error {
	expectedUserSID = strings.TrimSpace(expectedUserSID)
	if expectedUserSID == "" {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(taskSID), expectedUserSID) {
		return nil
	}
	return newIdentityError(identityKindMismatch, taskSID,
		"计划任务 %q 的主体是 SID %s，与预期身份 SID %s 不一致，拒绝按这个任务启动",
		taskName, taskSID, expectedUserSID)
}
