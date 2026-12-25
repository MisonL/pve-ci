# failureClass → 动作

| exit | failureClass | retryable | 动作 |
|---|---|---|---|
| 0 | (passed) | false | 无需动作 |
| 5 | no_change | false | 身份未变，产物未重建；可直接引用缓存 verdict |
| 10 | test_failed | false | 读 logs 定位失败断言；修代码/修断言，严禁重跑同一身份 |
| 10 | test_timeout | false | 读 logs 与步骤超时点；测试逻辑卡死按失败处理 |
| 10 | build_failed | false | 构建机编译失败/产物缺失或 sha 不符；读 build 日志改代码或 ci.json，不占 VM，不重跑 |
| 20 | infra_failed | true | 看 errorKind：capacity/build/reconcile/cleanup；预算内 CLI 自动重试一轮 |
| 20 | infra_timeout | true | 同上；若带 poisoned 标记则 VM 已不可信，等自动销毁 |
| 20 | cancelled | false | 服务端记录的取消（`run wait` 结论 / 人工中断远程 run）；`run cancel` 本身成功返回 0，取消结果看随后的 `run wait` / `run get`；确认 teardown 完成（status --json） |
| 20 | aborted | false | 终态不明（unknown_op）；v1 本地先 status --reconcile，v3 server 用 run get/run wait 取结论再定 |
| 20 | build_infra_failed | true | 构建机不可达/超时/回传失败；CLI 按预算自动重试（预留 VMID 不变，未进 VM） |
| 22 | (queue/lock) | false | 已有 leader；mode=attach 等结果或排队 |
| 30 | (schema) | false | ci.json/参数校验失败；按 stderr 修配置，不应重试 |
| 30 | config_invalid | false | 服务端解析/校验 ci.json 失败（含 `build[].timeout` 小于 1s 或解析不了的写法）；不占 VM，修配置后重新提交 |
| 40 | (preflight) | false | 按 references/preflight.md 逐项处置 |
| 130 | cancelled | false | 本地 run 进程收到 SIGINT；确认 teardown 完成后重跑 |
| 4 | (escape) | false | 逃生舱预览；需 --execute --yes 才执行 |
| 50 | internal | false | 流水线缺陷（证据不变量/状态机违例）；立即上报，不要重试掩盖 |
| 1 | (wrapper/tool) | false | 工具自身的就绪/自检不通过：precheck-wrapper 不就绪（已写 durable alert）/ skill check 失败 / supervisor audit 有发现；看 stderr 与 alert，按 preflight.md 或报告处置 |
| 2 | (usage) | false | 命令行旗标解析失败（未知旗标、旗标缺值）：修命令行后重试，不是 run 结论 |
| 30 | (usage) | false | 必填旗标缺失或值非法（如缺 `--id`、`--name`、`--node`，角色拼错）：修命令行后重试（与 schema 校验失败同码） |

## server 模式的命令行错误（不是 run verdict）

`run submit` / `run list` / `clusters` / `capacity` / `snapshot upload` 这类远程动词的失败由 HTTP 状态
映射而来，跟 verdict 里的 failureClass 无关（`cmd/pve-ci/client_exit.go`）：

| 现象 | exit | 动作 |
|---|---|---|
| `unauthenticated: login required (HTTP 401)`、403/404/409 等其余 4xx | 30 | 重新 `pve-ci login --server <url> --name <account> --cacert <ca>`，或改用 PAT（`--token`/`PVE_CI_TOKEN`）；403 是角色不够，别重试 |
| HTTP 408 / 429，以及 5xx、连不上、TLS 校验失败 | 20 | 会话与凭据没问题就等服务端恢复；`x509: certificate signed by unknown authority` 是漏了 `--cacert`，不要关证书校验 |
| 需要 `--project` / `--run-id` / `--step` / `--tar-sha` 之类缺失 | 30 | 补旗标；`run logs` 不带 `--step` 时必须先从 `run get` 的 verdict.steps 或 `run events` 取 step id |
| 未知旗标（如对 `capacity` 加 `--json`） | 2 | 这些命令的输出本身已是 JSON，去掉 `--json` 即可 |
| `skill install` / `skill where` 报「没找到仓库自带的 skill/」 | 30 | 不是环境坏了：skill 只随仓库分发，发布二进制里没有。`git clone https://github.com/MisonL/pve-ci` 后在仓库根跑，或取 Release 的 Source code 归档再 `pve-ci skill install --source <skill 目录>`，装完 `pve-ci skill check --dir <落点>` |
