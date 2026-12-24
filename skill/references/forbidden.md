# 禁则

- 不绕过 pve-ci CLI 直接 ssh/qm/pvesh/pvesm。
- 不修改服务端/本地账本与完整性对象：v1 的 `ledger.jsonl`、`cache.jsonl`、`checksums.sha256`、sealed 标记；
  v3 server 的 `ci.db`、run 归档与 manifest、`reap-hmac.key`、审计流水。要改状态只能走 CLI 动词或
  `pve-ci server migrate` / 恢复流程（见 install.md），不改文件内容。
- v3 server 模式下不直连 PVE 宿主或构建机补链路：宿主动词只经控制器到宿主的 `pve-ci@host` 强制命令
  通道暴露，绕过它（改 sshd/authorized_keys、手工跑 `pve-ci-host` 动词、手工 qm/pvesh）等于绕开归属与
  销毁证明，属禁则范围。要修通道按 deploy 文档由人执行。
- 不修改 ci.json 的断言/步骤让红变绿；确需变更走代码评审。
- 不对 900 以下 VM 做任何写操作；destroy 只走 CLI。
- 交互会话不执行 `pve-ci reap --execute`：CLI 直接拒绝（exit 20）；只有调度器角色能执行（非交互 + `PVE_CI_SCHEDULER_ROLE=scheduler`）。
- 不把未脱敏日志贴到公开渠道；`--redacted=false` 仅本机终端。
- 不删除或改写归档（logs --pin 只是豁免 GC）。
