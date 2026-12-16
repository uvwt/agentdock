package desktopruntime

// wantsHelp 判断参数里是否要求帮助。
// 桌面端 CLI 子命令（config/service/tunnel）在分发前统一拦截，
// 由各命令把帮助写到 stdout 并返回 nil，避免 flag 包把帮助当成解析错误。
func wantsHelp(args []string) bool {
	for _, arg := range args {
		switch arg {
		case "-h", "--help", "-help":
			return true
		}
	}
	return false
}
