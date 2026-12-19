# 禁则

- 不绕过 pve-ci CLI 直接 ssh/qm/pvesh/pvesm。
- 不修改 ledger.jsonl、cache.jsonl、checksums.sha256、sealed 标记。
- 不修改 ci.json 的断言/步骤让红变绿；确需变更走代码评审。
- 不对 900 以下 VM 做任何写操作；destroy 只走 CLI。
- 交互会话不执行 `pve-ci reap --execute`：CLI 直接拒绝（exit 20）；只有调度器角色能执行（非交互 + `PVE_CI_SCHEDULER_ROLE=scheduler`）。
- 不把未脱敏日志贴到公开渠道；`--redacted=false` 仅本机终端。
- 不删除或改写归档（logs --pin 只是豁免 GC）。
