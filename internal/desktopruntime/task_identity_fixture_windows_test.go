//go:build windows

package desktopruntime

import (
	"fmt"
	"strings"
	"testing"
)

// fakeAccountDirectory 是确定性账户目录夹具。
//
// 同名账户冲突需要的环境（计算机名与本地账户同名、域上有同名对象）在本机不可能为了
// 复现而制造，也不该改机器名或建账户。这里把账户查询替换成显式表，让"短名有多个候选"
// "短名落到域对象"这类条件能在隔离测试里稳定出现，且与真机证据明确区分。
type fakeAccountDirectory struct {
	host    string
	entries map[string]accountLookup
	failFor map[string]error
}

func newFakeAccountDirectory(host string) *fakeAccountDirectory {
	return &fakeAccountDirectory{
		host:    host,
		entries: map[string]accountLookup{},
		failFor: map[string]error{},
	}
}

// entryKey 统一 systemName 与账户名的大小写，保证夹具查表与 Windows 语义一致。
func entryKey(systemName, account string) string {
	return strings.ToLower(strings.TrimSpace(systemName)) + "|" + strings.ToLower(strings.TrimSpace(account))
}

// resolve 登记一条"按 systemName 解析 account 得到 result"的确定性结果。
func (f *fakeAccountDirectory) resolve(systemName, account string, result accountLookup) *fakeAccountDirectory {
	f.entries[entryKey(systemName, account)] = result
	return f
}

// fail 登记一条"按 systemName 解析 account 失败"的结果。
func (f *fakeAccountDirectory) fail(systemName, account string, err error) *fakeAccountDirectory {
	f.failFor[entryKey(systemName, account)] = err
	return f
}

func (f *fakeAccountDirectory) directory() accountDirectory {
	return accountDirectory{
		hostname: func() (string, error) { return f.host, nil },
		lookupAccount: func(systemName, account string) (accountLookup, error) {
			key := entryKey(systemName, account)
			if err, ok := f.failFor[key]; ok {
				return accountLookup{}, err
			}
			if result, ok := f.entries[key]; ok {
				return result, nil
			}
			return accountLookup{}, fmt.Errorf("账户 %q 在 %q 上不存在", account, systemName)
		},
	}
}

const (
	fakeLocalUserSID   = "S-1-5-21-4242-5151-6262-1001"
	fakeDomainUserSID  = "S-1-5-21-9999-8888-7777-1104"
	fakeComputerSID    = "S-1-5-21-4242-5151-6262-1000"
	fakeLocalGroupSID  = "S-1-5-21-4242-5151-6262-1002"
	fakeComputerName   = "ADMIN-PC"
	fakeShortUserName  = "Administrator"
	fakeQualifiedName  = fakeComputerName + `\` + fakeShortUserName
	fakeTaskXMLFmtHead = `<?xml version="1.0" encoding="UTF-16"?><Task xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task"><Principals><Principal id="Author"><UserId>`
	fakeTaskXMLFmtTail = `</UserId><LogonType>InteractiveToken</LogonType></Principal></Principals><Settings><Enabled>true</Enabled></Settings></Task>`
)

func fakeTaskXML(userID string) string {
	return fakeTaskXMLFmtHead + userID + fakeTaskXMLFmtTail
}

// 短名唯一可映射、限定名、SID 字面量这三类合法主体都必须继续通过。
func TestIdentityFixture接受唯一可映射的短名(t *testing.T) {
	// 短名在本机与默认顺序下解析到同一个用户 SID：唯一，可接受。
	unique := newFakeAccountDirectory(fakeComputerName).
		resolve("", fakeShortUserName, accountLookup{SID: fakeLocalUserSID, Domain: fakeComputerName, Kind: sidTypeUser}).
		resolve(fakeComputerName, fakeShortUserName, accountLookup{SID: fakeLocalUserSID, Domain: fakeComputerName, Kind: sidTypeUser}).
		// 限定名在 Windows 上是一次单独的查询，夹具也要登记，才能验证"已限定就不再猜"。
		resolve("", fakeQualifiedName, accountLookup{SID: fakeLocalUserSID, Domain: fakeComputerName, Kind: sidTypeUser})

	// 域用户的短名在本机没有同名账户：本机解析失败，只有一个候选，同样可接受。
	domainOnly := newFakeAccountDirectory(fakeComputerName).
		resolve("", "alice", accountLookup{SID: fakeDomainUserSID, Domain: "CORP", Kind: sidTypeUser}).
		fail(fakeComputerName, "alice", fmt.Errorf("账户不存在"))

	cases := []struct {
		name      string
		account   string
		directory accountDirectory
		wantSID   string
	}{
		{name: "短名在本机唯一映射", account: fakeShortUserName, directory: unique.directory(), wantSID: fakeLocalUserSID},
		{name: "短名只在本机外有候选", account: "alice", directory: domainOnly.directory(), wantSID: fakeDomainUserSID},
		{name: "限定的计算机账户名", account: fakeQualifiedName, directory: unique.directory(), wantSID: fakeLocalUserSID},
		{name: "用户 SID 字面量", account: fakeLocalUserSID, directory: unique.directory(), wantSID: fakeLocalUserSID},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveWindowsUserSIDWithDirectory(tc.account, tc.directory)
			if err != nil {
				t.Fatalf("身份 %q 应该被接受，实际报错: %v", tc.account, err)
			}
			if !strings.EqualFold(got, tc.wantSID) {
				t.Fatalf("身份 %q 解析成 %s，期望 %s", tc.account, got, tc.wantSID)
			}
		})
	}
}

// 短名歧义、落到域/组对象、解析不到，都必须拒绝，并且错误分类要能区分原因。
func TestIdentityFixture拒绝有歧义的短名(t *testing.T) {
	// 同名账户机器的核心形态：短名默认解析到域上的同名用户，本机也有同名用户，
	// 两路给出不同 SID —— 无法确定任务主体，必须拒绝而不是挑一个先用。
	ambiguousSIDs := newFakeAccountDirectory(fakeComputerName).
		resolve("", fakeShortUserName, accountLookup{SID: fakeDomainUserSID, Domain: "CORP", Kind: sidTypeUser}).
		resolve(fakeComputerName, fakeShortUserName, accountLookup{SID: fakeLocalUserSID, Domain: fakeComputerName, Kind: sidTypeUser})

	// 短名默认解析到计算机/域对象（类型 3），正是旧实现被误判成用户的那条路径。
	domainObject := newFakeAccountDirectory(fakeComputerName).
		resolve("", fakeShortUserName, accountLookup{SID: fakeComputerSID, Domain: fakeComputerName, Kind: sidTypeDomain})

	// 短名默认解析到组账户（类型 2）。
	groupObject := newFakeAccountDirectory(fakeComputerName).
		resolve("", fakeShortUserName, accountLookup{SID: fakeLocalGroupSID, Domain: fakeComputerName, Kind: sidTypeGroup})

	// 默认解析是用户，但本机同名对象是本地组：同样是两类对象混用。
	mixedLocalGroup := newFakeAccountDirectory(fakeComputerName).
		resolve("", fakeShortUserName, accountLookup{SID: fakeLocalUserSID, Domain: fakeComputerName, Kind: sidTypeUser}).
		resolve(fakeComputerName, fakeShortUserName, accountLookup{SID: fakeLocalGroupSID, Domain: fakeComputerName, Kind: sidTypeAlias})

	// 短名与计算机名完全相同：裸名字同时指向计算机账户与本地用户。
	sameAsHost := newFakeAccountDirectory(fakeComputerName).
		resolve("", fakeComputerName, accountLookup{SID: fakeLocalUserSID, Domain: fakeComputerName, Kind: sidTypeUser}).
		resolve(fakeComputerName, fakeComputerName, accountLookup{SID: fakeLocalUserSID, Domain: fakeComputerName, Kind: sidTypeUser})

	cases := []struct {
		name      string
		account   string
		directory accountDirectory
		wantKind  identityErrorKind
		wantText  string
	}{
		{name: "短名两个候选用户", account: fakeShortUserName, directory: ambiguousSIDs.directory(), wantKind: identityKindAmbiguous, wantText: "多个候选身份"},
		{name: "短名落到计算机账户对象", account: fakeShortUserName, directory: domainObject.directory(), wantKind: identityKindNotUser, wantText: "不是用户账户"},
		{name: "短名落到组账户", account: fakeShortUserName, directory: groupObject.directory(), wantKind: identityKindNotUser, wantText: "组账户"},
		{name: "本机同名是本地组", account: fakeShortUserName, directory: mixedLocalGroup.directory(), wantKind: identityKindAmbiguous, wantText: "同时指向两类对象"},
		{name: "短名与计算机名相同", account: fakeComputerName, directory: sameAsHost.directory(), wantKind: identityKindAmbiguous, wantText: "与本机计算机名"},
		{name: "账户名解析不到", account: "ghost", directory: newFakeAccountDirectory(fakeComputerName).directory(), wantKind: identityKindUnresolvable, wantText: "无法在域或本机解析"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveWindowsUserSIDWithDirectory(tc.account, tc.directory)
			if err == nil {
				t.Fatalf("身份 %q 不应该被接受，实际解析成 %s", tc.account, got)
			}
			if kind := identityErrorKindOf(err); kind != tc.wantKind {
				t.Fatalf("身份 %q 的错误分类是 %q，期望 %q；原始错误: %v", tc.account, kind, tc.wantKind, err)
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("身份 %q 的错误信息应包含 %q，实际: %v", tc.account, tc.wantText, err)
			}
		})
	}
}

// 注册定义只写短名时，唯一性判断必须生效：歧义短名要拒绝，唯一短名要通过。
func TestIdentityFixture注册定义中的短名主体(t *testing.T) {
	ambiguous := newFakeAccountDirectory(fakeComputerName).
		resolve("", fakeShortUserName, accountLookup{SID: fakeDomainUserSID, Domain: "CORP", Kind: sidTypeUser}).
		resolve(fakeComputerName, fakeShortUserName, accountLookup{SID: fakeLocalUserSID, Domain: fakeComputerName, Kind: sidTypeUser})

	unique := newFakeAccountDirectory(fakeComputerName).
		resolve("", fakeShortUserName, accountLookup{SID: fakeLocalUserSID, Domain: fakeComputerName, Kind: sidTypeUser}).
		resolve(fakeComputerName, fakeShortUserName, accountLookup{SID: fakeLocalUserSID, Domain: fakeComputerName, Kind: sidTypeUser})

	got, err := scheduledTaskUserSIDWithDirectory(fakeTaskXML(fakeShortUserName), unique.directory())
	if err != nil {
		t.Fatalf("注册定义里的唯一短名应该通过，实际报错: %v", err)
	}
	if !strings.EqualFold(got, fakeLocalUserSID) {
		t.Fatalf("注册定义里的唯一短名解析成 %s，期望 %s", got, fakeLocalUserSID)
	}

	if got, err := scheduledTaskUserSIDWithDirectory(fakeTaskXML(fakeShortUserName), ambiguous.directory()); err == nil {
		t.Fatalf("注册定义里的歧义短名不应被接受，实际解析成 %s", got)
	} else if kind := identityErrorKindOf(err); kind != identityKindAmbiguous {
		t.Fatalf("注册定义里的歧义短名分类是 %q，期望 %q；原始错误: %v", kind, identityKindAmbiguous, err)
	}
}

// 预期身份（--expected-user-sid / 安装器传入）必须能拦住"解析侥幸落到别的用户"的情况。
func TestIdentityFixture预期身份比对(t *testing.T) {
	cases := []struct {
		name       string
		taskSID    string
		expected   string
		wantKind   identityErrorKind
		wantReject bool
	}{
		{name: "一致", taskSID: fakeLocalUserSID, expected: fakeLocalUserSID},
		{name: "大小写不同仍算一致", taskSID: fakeLocalUserSID, expected: strings.ToLower(fakeLocalUserSID)},
		{name: "未传预期身份不比对", taskSID: fakeLocalUserSID, expected: "  "},
		{name: "解析到域同名用户", taskSID: fakeDomainUserSID, expected: fakeLocalUserSID, wantReject: true, wantKind: identityKindMismatch},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := compareTaskUserIdentity("AgentDock", tc.taskSID, tc.expected)
			if !tc.wantReject {
				if err != nil {
					t.Fatalf("预期身份 %q 与任务主体 %q 应该一致，实际报错: %v", tc.expected, tc.taskSID, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("任务主体 %q 与预期身份 %q 不一致时必须拒绝", tc.taskSID, tc.expected)
			}
			if kind := identityErrorKindOf(err); kind != tc.wantKind {
				t.Fatalf("分类是 %q，期望 %q；原始错误: %v", kind, tc.wantKind, err)
			}
			if !strings.Contains(err.Error(), "与预期身份") {
				t.Fatalf("错误信息应说明与预期身份不一致，实际: %v", err)
			}
		})
	}
}

// 启动路径里的完整链路：注册定义 + 预期身份一起校验，任一层不满足都不能启动。
func TestIdentityFixture启动前身份链路(t *testing.T) {
	directory := newFakeAccountDirectory(fakeComputerName).
		resolve("", fakeShortUserName, accountLookup{SID: fakeDomainUserSID, Domain: "CORP", Kind: sidTypeUser}).
		resolve(fakeComputerName, fakeShortUserName, accountLookup{SID: fakeLocalUserSID, Domain: fakeComputerName, Kind: sidTypeUser})

	taskSID, err := scheduledTaskUserSIDWithDirectory(fakeTaskXML(fakeShortUserName), directory.directory())
	if err == nil {
		t.Fatalf("歧义短名不应解析成功，实际得到 %s", taskSID)
	}

	// 即使注册定义给的是确定 SID，与预期身份不符同样要拒绝。
	if err := compareTaskUserIdentity("AgentDock", fakeDomainUserSID, fakeLocalUserSID); err == nil {
		t.Fatal("任务主体与预期身份不一致时必须拒绝启动")
	}
}

// 确保分类工具本身对非身份错误保持中立，不把别的错误误判成身份问题。
func TestIdentityErrorKindOf非身份错误(t *testing.T) {
	if kind := identityErrorKindOf(fmt.Errorf("普通错误")); kind != "" {
		t.Fatalf("非身份错误不应被分类，实际得到 %q", kind)
	}
	if kind := identityErrorKindOf(nil); kind != "" {
		t.Fatalf("空错误不应被分类，实际得到 %q", kind)
	}
	// 包装后仍然能取到分类，调用方按 %w 包装时不会丢信息。
	wrapped := fmt.Errorf("解析计划任务 AgentDock 的主体身份失败: %w", newIdentityError(identityKindAmbiguous, fakeShortUserName, "歧义"))
	if kind := identityErrorKindOf(wrapped); kind != identityKindAmbiguous {
		t.Fatalf("包装后的分类是 %q，期望 %q", kind, identityKindAmbiguous)
	}
	if !strings.Contains(wrapped.Error(), "主体身份失败") {
		t.Fatalf("包装后应保留上下文，实际: %v", wrapped)
	}
}
