package main

import (
	"flag"
	"fmt"
	"io"
	"strings"
)

// helpMainGroup 是帮助里的主参数小节标题。
const helpMainGroup = "参数"

// helpAdvancedGroup 只放安装脚本与 OS 适配层使用的参数。
// 这些参数必须继续可用，但不再和日常参数并排摆在一起。
const helpAdvancedGroup = "高级/内部参数（安装脚本与 OS 适配层使用，普通用户不用关心）"

// helpFlagGroup 是帮助里的一组参数：组标题 + 展示顺序。
// singleDash 为真时按 Go 单横线风格展示（顶层服务参数 -host），否则按子命令的
// 双横线风格展示（--install-root）。两套风格都必须沿用现有参数名。
type helpFlagGroup struct {
	title      string
	names      []string
	singleDash bool
}

// wantsHelp 判断参数是否在请求帮助。
// 各子命令在分发或解析之前先拦截，把帮助写到 stdout 并返回 nil，
// 这样帮助不会被 flag 包当成解析错误，也就不会有 “flag: help requested” 噪音。
func wantsHelp(args []string) bool {
	for _, arg := range args {
		switch arg {
		case "-h", "--help", "-help":
			return true
		}
	}
	return false
}

// newCommandFlagSet 创建子命令的 FlagSet。
// 解析错误仍写 stderr；帮助已由 wantsHelp 提前拦截，所以这里静音 flag 包
// 默认的 "Usage of agentdock ...:" 输出，避免英文单横线列表和错误路径互串。
func newCommandFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {}
	return flags
}

// writeCommandHelp 输出统一风格的子命令帮助：用法、参数分组、说明。
func writeCommandHelp(w io.Writer, usage []string, flags *flag.FlagSet, groups []helpFlagGroup, placeholders map[string]string, notes ...string) {
	fmt.Fprintln(w, "用法：")
	for _, line := range usage {
		fmt.Fprintf(w, "  %s\n", line)
	}
	if flags != nil {
		writeFlagGroups(w, flags, groups, placeholders)
	}
	if len(notes) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "说明：")
		for _, note := range notes {
			fmt.Fprintf(w, "  %s\n", note)
		}
	}
}

// writeFlagGroups 按双横线风格输出参数分组。
// 分组里写了但 FlagSet 没注册的名称直接跳过；注册了却没进任何分组的参数
// 追加到最后一组，保证仍然可用的参数不会在帮助里静默消失。
func writeFlagGroups(w io.Writer, flags *flag.FlagSet, groups []helpFlagGroup, placeholders map[string]string) {
	documented := make(map[string]bool, 16)
	rendered := make([]helpFlagGroup, 0, len(groups))
	for _, group := range groups {
		names := make([]string, 0, len(group.names))
		for _, name := range group.names {
			if documented[name] || flags.Lookup(name) == nil {
				continue
			}
			documented[name] = true
			names = append(names, name)
		}
		rendered = append(rendered, helpFlagGroup{title: group.title, names: names, singleDash: group.singleDash})
	}
	var leftovers []string
	flags.VisitAll(func(current *flag.Flag) {
		if !documented[current.Name] {
			leftovers = append(leftovers, current.Name)
		}
	})
	if len(leftovers) > 0 {
		if len(rendered) == 0 {
			rendered = append(rendered, helpFlagGroup{title: helpMainGroup})
		}
		last := len(rendered) - 1
		rendered[last].names = append(rendered[last].names, leftovers...)
	}
	for _, group := range rendered {
		if len(group.names) == 0 {
			continue
		}
		fmt.Fprintln(w)
		fmt.Fprintf(w, "%s：\n", group.title)
		lines := make([]string, 0, len(group.names))
		heads := make([]string, 0, len(group.names))
		width := 0
		for _, name := range group.names {
			head, desc := flagHeadAndUsage(flags.Lookup(name), placeholders[name], group.singleDash)
			heads = append(heads, head)
			lines = append(lines, desc)
			if headWidth := displayWidth(head); headWidth > width {
				width = headWidth
			}
		}
		for index, head := range heads {
			padding := strings.Repeat(" ", width-displayWidth(head)+2)
			if lines[index] == "" {
				fmt.Fprintf(w, "  %s\n", head)
				continue
			}
			fmt.Fprintf(w, "  %s%s%s\n", head, padding, lines[index])
		}
	}
}

// flagHeadAndUsage 生成 “-name <取值提示>”/“--name <取值提示>” 与中文说明两段文本。
func flagHeadAndUsage(current *flag.Flag, placeholder string, singleDash bool) (string, string) {
	if current == nil {
		return "", ""
	}
	value, usage := flag.UnquoteUsage(current)
	dash := "--"
	if singleDash {
		dash = "-"
	}
	head := dash + current.Name
	switch {
	case placeholder != "":
		head += " " + placeholder
	case value != "":
		head += " " + defaultPlaceholder(value)
	}
	description := strings.TrimSpace(usage)
	if defaultValue := current.DefValue; showDefault(current, defaultValue) {
		description = fmt.Sprintf("%s（默认 %s）", description, defaultValue)
	}
	return head, description
}

// displayWidth 估算文本在终端里的显示宽度：中日韩等宽字符按 2 列计算，
// 用于把参数说明对齐到同一列。
func displayWidth(text string) int {
	width := 0
	for _, r := range text {
		if wideRune(r) {
			width += 2
			continue
		}
		width++
	}
	return width
}

// wideRune 判断一个字符在终端里是否占两列。
func wideRune(r rune) bool {
	switch {
	case r < 0x1100:
		return false
	case r <= 0x115f:
		return true
	case r == 0x2329 || r == 0x232a:
		return true
	case r >= 0x2e80 && r <= 0xa4cf && r != 0x303f:
		return true
	case r >= 0xac00 && r <= 0xd7a3:
		return true
	case r >= 0xf900 && r <= 0xfaff:
		return true
	case r >= 0xfe30 && r <= 0xfe6f:
		return true
	case r >= 0xff00 && r <= 0xff60:
		return true
	case r >= 0xffe0 && r <= 0xffe6:
		return true
	default:
		return false
	}
}

// defaultPlaceholder 把 Go 的类型名换成中文取值提示。
func defaultPlaceholder(value string) string {
	switch value {
	case "string":
		return "<值>"
	case "int", "int64":
		return "<整数>"
	case "uint", "uint64":
		return "<整数>"
	case "float":
		return "<小数>"
	case "duration":
		return "<时长>"
	case "value":
		return "<值>"
	default:
		return "<" + value + ">"
	}
}

// showDefault 只在默认值本身有信息量时才展示，避免 “false”/“0”/空串占位。
func showDefault(current *flag.Flag, defaultValue string) bool {
	if defaultValue == "" {
		return false
	}
	if _, isBool := current.Value.(interface{ IsBoolFlag() bool }); isBool {
		return false
	}
	return defaultValue != "0"
}
