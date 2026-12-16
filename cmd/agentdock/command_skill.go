package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/uvwt/agentdock/internal/config"
	skills "github.com/uvwt/agentdock/internal/skill"
	skillbundle "github.com/uvwt/agentdock/internal/skill/bundle"
	skillstate "github.com/uvwt/agentdock/internal/skill/state"
)

func runSkillCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return skillCommandUsageError()
	}
	if wantsHelp(args) || args[0] == "help" {
		writeSkillCommandHelp(stdout)
		return nil
	}
	switch args[0] {
	case "bootstrap":
		return runSkillBootstrapCommand(ctx, args[1:], stdout, stderr)
	case "finalize-migration":
		if len(args) != 1 {
			return errors.New("用法：agentdock skill finalize-migration")
		}
		return runSkillFinalizeMigrationCommand(stdout)
	default:
		return skillCommandUsageError()
	}
}

func skillCommandUsageError() error {
	return errors.New("用法：agentdock skill bootstrap --bundle <目录>")
}

// writeSkillCommandHelp 输出 skill 子命令帮助。
// 以前 skill --help 只回一行用法并被当成错误（退出码 1），这里换成正规帮助段。
func writeSkillCommandHelp(w io.Writer) {
	writeCommandHelp(w, []string{
		"agentdock skill bootstrap --bundle <目录>",
		"agentdock skill finalize-migration",
	}, nil, nil, nil,
		"bootstrap 从 Release 随附的 Skill Bundle 安装核心 Skill，由安装脚本调用。",
		"finalize-migration 只在安装脚本完成 Skill 布局迁移后调用，用于清理旧布局备份。",
	)
}

func runSkillBootstrapCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := newCommandFlagSet("agentdock skill bootstrap", stderr)
	bundleDir := flags.String("bundle", "", "Release 随附 Skill Bundle 目录")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || strings.TrimSpace(*bundleDir) == "" {
		return errors.New("用法：agentdock skill bootstrap --bundle <目录>")
	}

	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	if err := cfg.Normalize(); err != nil {
		return err
	}
	state, err := skillstate.New(config.SkillDir(cfg))
	if err != nil {
		return err
	}
	manager, err := skills.New(state)
	if err != nil {
		return err
	}
	if _, err := skills.MigrateLegacyLayoutForUpdate(ctx, cfg.AgentDockHome, manager); err != nil {
		return err
	}
	result, err := skillbundle.Bootstrap(ctx, state, manager, *bundleDir)
	if err != nil {
		return err
	}
	for _, item := range result.Skills {
		fmt.Fprintf(stdout, "bundled skill installed: %s %s\n", item.Name, item.ContentDigest)
	}
	return nil
}

func runSkillFinalizeMigrationCommand(stdout io.Writer) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	if err := cfg.Normalize(); err != nil {
		return err
	}
	backup, err := skills.FinalizeLegacyMigration(cfg.AgentDockHome)
	if err != nil {
		return err
	}
	if backup != "" {
		fmt.Fprintf(stdout, "legacy Skill migration finalized: %s\n", backup)
	}
	return nil
}
