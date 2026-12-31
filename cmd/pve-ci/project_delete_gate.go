package main

import "fmt"

// projectDeleteGate 是 `pve-ci project delete` 的确认门。
//
// 为什么需要：服务端 DELETE /v1/projects/{id} 会级联删掉该项目的
// runs / event / lease / vm_allocation / run_attempt / tokens / ci_configs /
// source_snapshots（internal/store.DeleteProject），handler 之后还会清快照文件——
// 打错一个项目号就把另一个项目的整段历史带走，而且没有预览路径。
// 同仓的另两个不可逆入口早有门禁（reapExecutionGate：交互终端 + 调度器角色），
// 这个动词此前只有 org 管理员这一道门。
//
// 口径：必须显式 --yes，并用 --confirm 逐字重复同一个项目号。两者都齐且逐字相同才放行；
// 不做大小写折叠、不做去空白 trimming——确认串必须与目标是同一个字符串。
// 注意这是 CLI 层的门：直接调 API 不受它约束，服务端侧的确认/审批属二期
// （见 docs/operations.md §6 残余风险）。
type projectDeleteGate struct {
	ID      string
	Confirm string
	Yes     bool
}

func (g projectDeleteGate) check() error {
	if !g.Yes {
		return fmt.Errorf("project delete 不可逆（连带删除该项目的 run 历史、令牌与配置）："+
			"需要 --yes，并用 --confirm %s 逐字重复项目号", g.ID)
	}
	if g.Confirm == "" {
		return fmt.Errorf("project delete: 已带 --yes，但缺 --confirm——"+
			"用它逐字重复要删除的项目号（%s），先跑 pve-ci run list --project %s 核对", g.ID, g.ID)
	}
	if g.Confirm != g.ID {
		return fmt.Errorf("project delete: --confirm(%q) 与 --id(%q) 不一致——"+
			"确认要删的就是 %s 后，用同一串重跑 --yes --confirm %s", g.Confirm, g.ID, g.ID, g.ID)
	}
	return nil
}
