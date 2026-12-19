package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/term"
)

// 破坏性回收（reap --execute）的角色门禁。
//
// 约束来源：交互 agent 只允许 --dry-run 预览，--execute 仅限 scheduler 角色。
// 此前这条只写在文档里，代码上没有约束——任何能读状态目录的交互会话都能直接
// 销毁 9xx 的 VM/ISO。这里把它落到代码里：
//
//  1. 交互会话（stdin 是 TTY）一律拒绝：终端里跑 pve-ci 的人或 agent 不会误触销毁。
//  2. 非交互环境必须显式声明调度器角色：PVE_CI_SCHEDULER_ROLE=scheduler。
//
// 真正的授权边界在系统账号上（状态目录 0700、密钥 0600）；这里的门禁防的是
// 同一账号下的交互误用和 agent 顺手执行，不是防同一账号的恶意用户。
const (
	reapSchedulerRoleEnv   = "PVE_CI_SCHEDULER_ROLE"
	reapSchedulerRoleValue = "scheduler"
)

// reapInteractive 判断当前是不是交互会话（stdin 是 TTY）。测试可替换。
var reapInteractive = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// reapExecutionGate 汇总破坏性路径的准入条件。
type reapExecutionGate struct {
	Interactive bool
	Role        string
}

func (g reapExecutionGate) check() error {
	if g.Interactive {
		return errors.New("--execute 仅限调度器角色：当前是交互会话；交互排查请用 --dry-run（只读预览）")
	}
	if g.Role != reapSchedulerRoleValue {
		return fmt.Errorf("--execute 仅限调度器角色：需要环境变量 %s=%s", reapSchedulerRoleEnv, reapSchedulerRoleValue)
	}
	return nil
}
