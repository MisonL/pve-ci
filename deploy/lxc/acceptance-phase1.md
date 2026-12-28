# 一期验收记录（hello-win）

目标：证明 v3 一期在真实 PVE + Windows CI 上跑通正向链路，并把每类失败映射到正确的
`failureClass`/退出码，且清理与证据都真实发生。

## 0. 前置

- LXC 按 `deploy/lxc/install.md` 部署；`server migrate` 已跑；管理员已 login。
- 宿主 wrapper/sudoers 已装（`deploy/pve-host/selftest.sh` 通过）。
- Windows CI 构建机就绪：Go、Git Bash、固定 host key；hello-win 产物为 PE32+ 控制台。
- `PVE_CI_FAULT_ALLOW=1` 只在演练时设置，平时不设。

## 1. 建项目与配置

```sh
pve-ci project create --id hello-win --name hello-win
pve-ci cluster add --id c1 --node <pve-node>
pve-ci config publish --project hello-win --file examples/hello-win/ci.json   # 记 config_sha
tar -C examples/hello-win -cf /tmp/src.tar .                                  # 以项目目录为 tar 根
pve-ci snapshot upload --project hello-win --file /tmp/src.tar               # 记 tarSha
```

## 2. 正向

```sh
SERVER=... CACERT=... CONFIG_SHA=... TAR_SHA=... scripts/acceptance/run-phase1.sh
```

断言：

- `state=done`、`verdict.status=passed`；
- `cleanup.destroyed=true` 且 `cleanup.isoDeleted=true`；
- events 含 `clone_started`、`destroy_issued`、`destroyed`；
- 归档 tar 的 `X-Archive-SHA256` 与 `pve-ci run artifacts` 输出一致；
- `/events`、`/logs`、归档正文无 `PVEAPIToken=` 原文。

## 3. 负向变体

每个变体：`config publish` 发布对应 ci.json 变体 → 得到新 `config_sha` → 提交并核对。

| 变体 | 注入 | 期望 |
|---|---|---|
| 断言失败 | 改 guest 断言行 | `test_failed`（exit 10），不重试；archives 保留 steps |
| 步骤超时 | 步骤 timeout 调小 | `test_timeout`（exit 10），teardown 仍完成 |
| 构建机不可达 | `PVE_CI_FAULT=build_unreachable` | `build_infra_failed`（exit 20），重试 ≤2 后终止，未进 VM |
| 编译失败 | 改源码使其编译不过 | `build_failed`（exit 10），不重试 |
| 队列超时 | `queueDeadline` 调小 + 制造排队 | `queue_refused`（exit 22），不占 VM |
| 配置非法 | 发布坏 ci.json | `config_invalid`（exit 30），不占 VM |
| candidate 后崩溃 | `PVE_CI_FAULT=after_candidate`（exit 137） | 重启后 Reconcile：无 VM→`aborted`；有 VM→`unreachable`→`done`+lost，均不 clone |
| 取消 | 运行中 `pve-ci run cancel` | 终态 `cancelled`（exit 20），teardown 完成 |
| 日志写入失败 | `PVE_CI_FAULT=journal_fail` | 破坏性动作前中止（意图先写后执行） |

注入后务必重启 server 让环境生效，并记录每项的 `runId`、`failureClass`、退出码与事件序列。

自动化变体 JSON 在 `scripts/acceptance/variants/`（`TestAcceptanceVariantsContract` 钉住结构与
`net-gateway`/`egress-blocked` 断言）。`egress-blocked` 用管理网侧可达的 `223.5.5.5` 作为目标——
先确认管理网能 ping 通它，否则 exit 1 只说明不可达，证明不了网关 forward 丢弃；换到别的环境时
把目标换成那里管理网可达的地址并重新发布。

## 4. 运维项

```sh
# 日志轮转：撑大后重启，启动即轮转
scripts/acceptance/gen-log.sh /var/lib/pve-ci 60
systemctl restart pve-ci.service
ls /var/lib/pve-ci/logs/            # 期望 server-*.log.gz，且留存份数 ≤5

# 备份/恢复演练（隔离 LXC）：备份集是 sets/<stamp>/（ci.db + state/ 同一集合）。
# 完整脚本见 deploy/lxc/install.md §5「恢复演练」：解密/完整性/migrate 校验全部在临时目录
# 通过后才 systemctl stop 并切换，失败自动回滚。
# 已废弃顺序：不要照抄旧流程的「先 systemctl stop 再校验」（会无谓中断线上服务）；
# 旧的顶层 /var/backups/pve-ci/ci-<stamp>.db 布局已移除，别再按它恢复。
# 下面只做只读体检，服务保持运行；停服务/切换/回滚由 install.md §5 的 restore-drill.sh 负责：
SET=/var/backups/pve-ci/sets/<stamp>
[ -s "$SET/ci.db" ] && [ -s "$SET/state/reap-hmac.key" ] || { echo "incomplete set" >&2; exit 1; }
sqlite3 "$SET/ci.db" 'PRAGMA integrity_check;'              # ok

# 升级/回滚：替换二进制 → server migrate → 启动；回滚换回上一版二进制
```

## 5. 记录

把每步的命令、退出码、关键 JSON 与观察到的清理证据贴在本文件末尾（或链接到内部知识库）。
P0–P3 未清或回滚不可用时，不开 go/no-go。

---

## 6. 2026-12-17 真机验收记录（hello-win）

前置：LXC 110 控制器 + PVE 9.3.1 宿主（`<pve-host>:8164`）+ Windows CI 构建机（`<win-build>:8165`）。
客户端 `HOME=/tmp/pve-ci-accept-home`，CLI `./dist/pve-ci`，`--server https://<controller>:8165 --cacert <ca.pem>`。
所有负向变体经 `config publish` 产生独立 `config_sha`；故障注入只经 `PVE_CI_FAULT_ALLOW=1` + `PVE_CI_FAULT`（systemd drop-in 后重启）。

### 6.1 正向（run `20261217T040310-hellowin-2fa1`，config_sha 15a68d…，tarSha 38635f…）

- `state=done`、`status=passed`、`assertsPassed=2`；
- `cleanup.destroyed=true`、`cleanup.isoDeleted=true`；
- events 含 `clone_started`/`destroy_issued`/`destroyed`/`iso_delete_issued`/`iso_deleted`；
- 归档 `X-Archive-SHA256=b16b9d45…` 与 `run artifacts` 输出一致；归档无 `PVEAPIToken=` 原文。

### 6.2 负向矩阵（每项：runId → failureClass / 退出码 / 事件证据）

| 变体 | runId | failureClass / 退出码 | 关键证据 |
|---|---|---|---|
| 断言失败（min-build 99999） | `20261217T041103-hellowin-9364` | `test_failed` / 10 | exitCode 1，不重试，cleanup destroyed+isoDeleted |
| 构建守卫失败（other-exe） | `20261217T041530-hellowin-f4dd` | `build_failed` / 10 | 无 `clone_started` |
| 构建机不可达 | `20261217T044223-hellowin-04f6` | `build_infra_failed` / 20 | 3 次 attempt（重试 ≤2），无 `clone_started` |
| 队列超时 | `20261217T043856-hellowin-127b` | `queue_refused` / 22 | 未占 VM，`retryable=false` |
| 配置非法 | `20261217T042812-hellowin-2af4` | `config_invalid` / 30 | 无 VM 事件，`retryable=false` |
| 编译失败（真语法错，平铺快照） | `20261217T134139-hellowin-5306` | `build_failed` / 10（`run wait` 按 verdict 映码） | verdict errorKind 含编译诊断 `.\main.go:3:13: syntax error`（stderr 进 verdict，§6.4-2），无 `clone_started`，不重试 |
| 步骤超时（ping 120s，timeout 60s） | `20261217T133647-hellowin-cf01` | `test_timeout` / 10（`run wait` 按 verdict 映码） | step state=timeout、durationMs≈64s、`wrapped process exited via taskkill`（taskkill /PID 修复后真机终止证据成立），`retryable=false`，cleanup destroyed+isoDeleted |
| VM 出站（自动化变体） | `20261217T161951-hellowin-00f2` | `passed` | `net-gateway` ping 网关 exit 0（DHCP/内网正常）；`egress-blocked` ping TEST-NET-3 经网关 forward exit 1（断言 [1] 成立，forward policy drop 生效）；`run-exe` 照常通过；无需 keep-on-failure（变体替代原手工方案） |
| worker kill（步骤运行中 kill -9） | `20261217T163334-hellowin-7113` | `aborted` / 20 | `run-exe` 步骤运行中 kill -9，systemd 自动重启；`clone_started` 仍 1（不重派），run 停 `running` 至租约过期（drop-in 把 run-deadline 缩到 10m）；reconcile 接管：epoch 2 事件 `destroy_issued{by:reconcile}`→`destroyed`→`iso_delete_issued`→`iso_deleted`，verdict `aborted`、err `lost: owner died after VM existed; adopted teardown`、cleanup 双 true |
| candidate 后崩溃 | `20261217T050536-hellowin-e1a5`（修复前）/ `20261217T062304-hellowin-a15a`（修复后） | `aborted` / 20 | 单次 `clone_started`（vmid 901），无二次 clone；接管后 `destroy_issued{by:reconcile}`→`destroyed`→`iso_delete_issued`→`iso_deleted` |
| 取消（运行中） | `20261217T043742-hellowin-6721` | `cancelled` / 20 | teardown 完成，destroyed+isoDeleted true |
| 日志写入失败 | `20261217T044319-hellowin-167a` | `infra_failed`（err `vm_prepare: clone intent: journal: injected failure`） | 无 `clone_started`/`destroy` |
| 削弱快照 | `20261217T042120-hellowin-44c4` | `passed` | 用注册表配置执行，忽略快照内弱 ci.json |
| 快照路径越界 | — | 400 `path_escape` | 无 run |
| 快照超限 | — | 413 `snapshot_too_large` | 257MiB，无 run |
| 跨项目访问 | — | 403 `forbidden` | p2 runner token，审计 `read_run denied` |
| 取消他人 run | — | 403 `forbidden` | p2 runner token |
| 无 CSRF（cookie-only 写） | — | 403 `csrf_required` | 审计 `csrf denied` |
| cookie+Bearer | — | 400 `dual_credentials` | — |
| 同内容并发 | `20261217T065207-hellowin-511e` + `…e78a` | `passed`（1 leader + 1 attached） | follower `attachedTo`=leader，0 事件（仅 leader 执行） |
| 不同内容并发 | `20261217T065541-hellowin-8f8d` + `…9883` | `passed` ×2 | 严格串行：A done 后才 B running |

**2026-12-23 复评新增/改判的契约码**（下表是本轮改动引入的出口，全部有单测钉死；**真机验收待补**，不要把单测当上表那类实跑证据）：

| 场景 | 期望 | 备注 |
|---|---|---|
| 快照上传 Content-Type 不是 `application/x-tar` | 415 `unsupported_media_type` | spec §25.1 |
| 快照 tar 结构超限（单条目/总量/条目数） | 400 `archive_too_large` | 与 413 `snapshot_too_large`（请求体超 `MaxSourceBytes`）分开 |
| 提交引用别的项目的 tarSHA | 403 `forbidden` | 此前是 422 `unknown_snapshot_or_config` |
| 同 IP 连续撞口令超过登录速率窗口 | 429 + `Retry-After` | 账号锁定仍是 423，也带 `Retry-After` |
| 认证/存储查询期间 DB 故障 | 500（不再是 401/404/400） | 含 authenticate、revoke、快照落盘、run 查询 |

### 6.3 修复：接管路径的 ISO 清理与 cleanup 证据

首次 candidate 崩溃重演（`20261217T050536-hellowin-e1a5`）暴露两点：

1. `Reconcile.adoptOrAbort` 只销毁 VM，不删该 run 的 ISO —— 事件流缺 `iso_delete_issued`/`iso_deleted`（v3 §25.6 要求进程内 reconcile 收敛 ISO 残留）。
2. 接管后的 verdict `cleanup={destroyed:false,isoDeleted:false}` —— `classVerdict` 只填 status/failureClass/errorKind。

修复（commit `f19aa41`）：`adoptOrAbort` 与 `reapListed` 在证实销毁后追加 `deleteRunISO`（`iso_delete_issued` → 删除 → `GONE` → `iso_deleted`）；`lostVerdict` 写实 cleanup；`reconcile` 增加 `sweepOrphanISOs` 按 runID 回收终态且不在保留期的 ISO（未知 runID、活跃、保留一律不动）。TDD 新增 4 个 worker 测试 + 1 个 pipeline 测试（RED→GREEN）。

修复后重演（`20261217T062304-hellowin-a15a`）：`done/aborted`、`cleanup={destroyed:true,isoDeleted:true}`、事件含 `iso_delete_issued`→`iso_deleted`；首轮卡住的 `20261217T044354-hellowin-27dd` 也自然收敛为同样结果。

接管还暴露第三处残留，位置在控制器本地而不是 PVE 存储：三个崩溃 run 各留下
`<stateDir>/ci-<runID>.iso`、`<stateDir>/staging-<随机>`、`<stateDir>/work/<runID>`（约 4.5MiB/run），
`Reconcile` 从不回头扫这些目录——`staging` 目录名里不带 runID，归属根本无从判断。

修复（commit `b775eeb`）：`staging.AssembleTree` 的目录前缀改为 `staging-<runID>-<随机>`；
`Reconcile` 增加 `sweepLocalArtifacts`，只删「run 行已终态且保留期已过」的
`ci-<runID>.iso` / `staging-<runID>-*` / `work/<runID>`，认不出归属的名字一律不动。
TDD 新增 `TestAssembleTreeStagingDirCarriesRunID`、`TestReconcileSweepsLocalStagingArtifacts`（RED→GREEN）。

部署 `b775eeb` 后核对状态目录：`ci-*.iso` 与 `work/` 条目已被扫掉；
崩溃时留下的三个**旧格式** `staging-<随机>` 目录（04:44 / 05:05 / 06:23）仍在，
这正是设计如此——名字里没有 runID，程序不会去猜它属于谁。它们是一次性的历史残留，
由验收收尾手工删除（见 §6.7）；此后任何崩溃都会留下可归属的名字，由 `Reconcile` 自动回收。

### 6.4 补测两行矩阵暴露的三个缺陷（2026-12-17 下午）

负向矩阵里「步骤超时」与「编译失败」两行在首轮验收未跑到；补跑时各暴露一个真缺陷、
外加一个证据缺口（服务端本地模式 `pve-ci run` 的退出码映射本身有测试，未受影响；
`run wait` 也按 verdict 的 `failureClass` 映码，码表见 `docs/usage.md` §5 与
`skill/references/errors.md`——原先列在 README，0.1.1 的文档瘦身把它迁到了这两处）。

1. **taskkill 参数用错，超时全被误判 poisoned**（commit `7694817`）。
   `killAndVerify` 发的是 `taskkill /T /F <pid>`——裸位置参数不是 taskkill 的语法
   （微软文档：PID 必须走 `/PID`），命令报 `Invalid argument/option` 直接退出，
   进程一个没杀；复核窗口跑满后把一次普通 `test_timeout` 判成 poisoned →
   可重试的 `infra_failed`，白克隆一台 VM（首轮 `20261217T112053-hellowin-e1a3`、
   加宽窗口后 `20261217T125150-hellowin-aa91` 仍复现——窗口不是根因，参数才是）。
   修复：argv 改 `taskkill /T /F /PID <pid>`；taskkill 非零退出码与其 stderr
   进入 poisoned 信息（分得清「杀不掉」「参数错」「transport 挂」）。
   RED 测试断言完整 argv；旧测试从未检查 taskkill 参数，这正是漏网点。
   复测 `20261217T133647-hellowin-cf01`：`test_timeout` / 不重试 /
   `wrapped process exited via taskkill`（真机终止证据成立），teardown 完成。

2. **build_failed 的 verdict 丢编译诊断**（commit `35b6c1a`）。
   `classify` 与 `PVECI-BUILDFAIL` 分支只 tail stdout——编译器把诊断写在 stderr
   （Go：`.\main.go:3:13: syntax error`），而 build-failed run 不产生归档，
   这条信息是唯一证据（首轮 `20261217T124844-hellowin-4812` 的 verdict 只有 marker）。
   修复：两处错误信息拼接 stderr 并剥 PowerShell CLIXML 序列化块。
   RED 测试用带 CLIXML 的 stderr 夹具。
   复测同快照 `20261217T134139-hellowin-5306`：verdict errorKind 含
   `| stderr: # example.com/hello-win\n.\main.go:3:13: syntax error: unexpected name syntax`。

3. **源码快照校验拒合法平铺 tar**（commit `570e8f2`，见 §6.5）。
   `tar -C . -cf src.tar examples/hello-win` 产生的 `./` 前缀与目录项被
   validator 误判为非法/冲突，首次上传 `unsupported_entry`。

### 6.5 源码快照校验缺陷（commit 570e8f2）

当时文档里给的打包命令 `tar -C . -cf src.tar examples/hello-win` 打出来的 tar 带
`./` 前缀和目录项（`./examples/`、`./examples/hello-win/`），上传时被
`internal/source` validator 拒为 `unsupported_entry`（该命令后来发现还放错了
根目录——v3 构建后端从 tar 根执行，不应用 `repoDir`，文档已更正为项目根 tar）。两处缺陷：

- `cleanPath` 不认 `.` 段，`./examples/x` 被判非法路径；
- 文件/目录冲突检查把目录项和文件混在同一个 `seen` 集合里，任何递归 tar 都
  会被判「同一路径既是文件又是目录」。

修复：`cleanPath` 丢弃 `.` 段（空段列表只算归档根的目录项，普通文件落根仍拒）；
冲突检查只看普通文件集合。RED 测试：`TestValidateAcceptsRecursiveDirectoryEntries`、
`TestValidateAcceptsDotRelativePaths`、`TestValidateStillRejectsFileUsedAsDirectory`、
`TestValidateRejectsRegularFileAtArchiveRoot`。

### 6.6 运维项演练（2026-12-17，控制器 LXC 110）

**备份 timer**：`pve-ci-backup.timer` 此前只装未启（install.md 也漏了 enable 步骤）。
启用前手工跑 `pve-ci-backup.service`（exit 0）暴露一个真缺陷：`OnFailure=` 写在
`[Service]` 段被 systemd 忽略（journal 警告 `Unknown key 'OnFailure'`），备份失败告警
整条失效。修复：移回 `[Unit]` 段；`TestOnFailureIsInUnitSection`（internal/config/deploy_test.go）
按段位解析守护
（旧 `TestLXCUnitsContract` 只查子串，测不出段位错误）。修复后重新部署并
`enable --now`：timer 生效（下次 03:30，Persistent=true），service 重跑 exit 0、journal
无 Unknown key。备份落点本就是宿主独立卷（CT `mp0` → 宿主 `<pve-data-mount>/pve-ci-backup`，
1.9T hdd 存储），与 CT rootfs 分离，满足 install.md「独立卷/远端」要求。

**日志轮转**：`gen-log.sh /var/lib/pve-ci 60` 写出 61MiB → `systemctl restart pve-ci.service`：
`logs/server-20261217T071612.log.gz`（230558 字节，0600）+ 新的 0 字节 `server.log`；留存份数 ≤5。

> 以下「备份/恢复」「升级/回滚」五条是 2026-12-17 当时演练的原始记录（保留原样）。
> 该次演练用的恢复步骤早于 install.md §5 的回滚加固（`set -euo pipefail`、停服务失败中止、
> 切换后 chown/启动失败自动回滚）；记录里体现的「先停服务再校验」顺序已废弃，
> 现行恢复脚本以 deploy/lxc/install.md §5 为准（先校验后停服务）。

**备份/恢复**（隔离到 `/tmp/pve-ci-restore` 验证，未覆盖线上）：
- `backup.sh /var/lib/pve-ci /var/backups/pve-ci` → `ci-20261217T071935Z.db`（303104 字节，0600）+ `state/`（0700）。
- 恢复后 `sqlite3 ... "PRAGMA integrity_check;"` → `ok`；`server migrate` → `schema=1 hmacFingerprint=5a1606b4…`（与线上当年指纹一致）；
- 历史可读：`select count(*), max(created_at) from runs` → `23|1797490542536842650`；API `GET /v1/runs?project=hello-win` 200、23 条。

**升级/回滚**：
- 回滚到上一提交二进制（bde4ee8）：`server migrate` → 同指纹，`readyz=200`，历史 23 条可读；
- 升级回新二进制（f19aa41，sha 29568d11…）：`server migrate` → 同指纹，`readyz=200`。

演练后已清理 `/tmp/pve-ci-restore`、临时二进制、`/usr/local/lib/pve-ci/pve-ci.prev`，无遗留 drop-in。

### 6.7 已删除的临时对象

- 临时项目 `p2`（用于跨项目/取消他人 run 测试）及其 runner token 已删除。
- 所有注入用 systemd drop-in `/etc/systemd/system/pve-ci.service.d/accept.conf` 已移除，服务器已恢复默认配置并重启（`readyz=200`）。
- 收尾又清掉：临时管理员 `acc-20261217` 及其会话（离线删除，users 只剩 admin）、`/root/.acc-pw`、
  `/root/.config/pve-ci/client.json`、`/usr/local/bin/pve-ci.{bad,old,old2}`、控制器私有 tmp 的
  构建临时目录、`/usr/local/lib/pve-ci/pve-ci.prev`（后续部署重新产生的旧二进制副本）、
  `/var/backups/pve-ci/pre-acc-*.db`（建临时管理员前的安全备份，账号已删除故不再需要）。
  脱敏前的私有历史 bundle 不在控制器上，本机保留未动。

### 6.8 2026-12-22 手工复跑（v3 按需触发）与快照根目录缺陷

v1 的 launchd nightly/reap 按割接步骤停用后，按文档在控制机手工走了一遍 v3 按需链路
（安装 0.1.0 CLI、`--cacert` 固定服务端证书、`login` 建会话）。首次照文档打包上传后
构建失败，暴露文档缺陷：

- 照 `examples/README.md` 的 `tar -C . -cf /tmp/src.tar examples/hello-win` 打包
  （repo 根 tar，tarSha `fddcddab…`）→ run `20261221T175950-hellowin-41490ce7`
  → `build_failed`（exit 10），构建机报 `go: go.mod file not found`。
  原因：v3 的 `windows-ci` 构建后端把 tar 解到 `C:\ci\runs\<runId>\src` 后直接从
  tar 根执行 build 步骤，不应用 `ci.json` 的 `repoDir`（只有 v1 本地流程用 `repoDir`）。
- 改以项目目录为根：`tar -C examples/hello-win -cf /tmp/src.tar .`
  （tarSha `3ca6c81c…`，contentSha `5bfc6abf…` 与验收正向 run
  `20261217T040310-hellowin-2fa1` 的 `verdict.source.sha` 相同）→ run
  `20261221T190310-hellowin-f730874a` → `passed`、`cachedFromRunId=null`。

修复：`examples/README.md`、`deploy/lxc/install.md`、本文件 §1 的打包命令改为项目根
tar，并写明 server 模式不应用 `repoDir`。v1 本地流程（`dist/pve-ci run --ci-file`）
不受影响。

### 6.9 2026-12-23 Round-4 部署与 egress-blocked 变体复验

**生产部署**（Round-4 复评修复，均先备份再改）：

- 网关 CT：部署仓库版 `nftables.conf`（`input` policy drop；eth1 只放 DHCP udp 67 与到
  `198.51.100.1` 的 DNS/ICMP echo；`forward` 只放 `iifname eth0 oifname eth1` 且
  `ip saddr { controller, host } ip daddr 198.51.100.0/24`）、`dnsmasq-pve-ci.conf`（加
  `no-hosts`）、`99-pve-ci.conf`（eth1 `disable_ipv6=1`、`all.forwarding=0`）。验证：
  `nft list chain inet filter input/forward` 与仓库一致；`sysctl net.ipv6.conf.eth1.disable_ipv6=1`、
  `ip -6 addr show eth1` 空；dnsmasq 非 loopback 只绑 IPv4（`198.51.100.1:53`、`0.0.0.0%eth1:67`；loopback 另有 `127.0.0.1:53` 与 `[::1]:53`）；
  `nslookup pve-ci-gw.<domain> 198.51.100.1` 返回 REFUSED（`/etc/hosts` 不再泄漏给测试网）。
  备份：`/root/pre-r4b-20261224/{nftables.conf,dnsmasq.conf,99-pve-ci.conf}`。
- PVE 宿主：`/etc/network/interfaces` 的 vmbr-ci 段加
  `post-up sysctl -q -w net.ipv6.conf.vmbr-ci.disable_ipv6=1` 并立即生效（`ip -6 addr show vmbr-ci` 无
  inet6）；装新 `/usr/local/sbin/pve-ci-host`（exposure-probe 增加宿主 → guest ping 正向对照，
  sha `e6a16da6…`）；`pve-ci-route.service` 换上无占位数字注释的版本。备份在
  `/root/pre-r4b-20261224/`。
- 控制器 CT：重编二进制（`make build`，`--version` = `0.1.0 (contract 1, commit dee3de9)`）、
  装 `sudo`（`sudo -u pve-ci true` 通过）；`/etc/pve-ci/default.json` 的 `backupWindow` 置空；
  删除孤儿已吊销 token `t_6860cfbac8ec6b93`（项目 p2 不存在；删前备份
  `/var/backups/pve-ci/ci-before-r4b-20261223T163319Z.db`，`changes()=1`）；清理临时脚本与旧二进制，
  迁移工作目录备份到 `/root/pre-r4b-20261224/backup-work-20261223` 后移除。本机 CLI 同步重编为
  `0.1.0 (contract 1, commit …)`。

**验收复跑**（`scripts/acceptance/variants/egress-blocked.json` → config_sha `12e3713e…`；
`tar -C examples/hello-win -cf /tmp/src.tar .` → tarSha `3ca6c81c…`、contentSha `5bfc6abf…`）：

- 首次 `20261223T163858-hellowin-60d306d4`：`build_infra_failed` / timeout，build 180s——Round-3
  `f60d1c4` 给限时构建步骤加的后台 `sleep` 监视器让 Windows OpenSSH 等子进程退出才关会话
  （真机复现：`go build` 完成 533ms 后 ssh 仍挂 180s）。修复 `346f2e5`：改前台 coreutils
  `timeout -k 5 <secs>`，步骤体写进 `.pve-ci-step-<n>.sh`。
- 第二次 `20261223T181001-hellowin-5632ac75`：`build_infra_failed` / `io: read/write on closed pipe`，
  build 2s 即返回（构建本身已成功）——`downloadProducts` 在 `tar.Reader` 读完 EOF 零块后立刻关读端，
  Windows 系统 tar 的 10KiB 记录填充还没写完。修复 `dee3de9`：成功路径先 `io.Copy(io.Discard, pr)`
  排空余量再关读端；两处都补了先红后绿的测试。
- 终跑 `20261223T233818-hellowin-a625a1b8`（二进制 commit `dee3de9`，`--force`）：
  `state=done`、`status=passed`；`timings={build:2,boot:71,steps:52,teardown:14}`；
  `cleanup={destroyed:true,isoDeleted:true}`、`checks` 全 true；`attestation.preChecksSha=44117fff…`
  （该值是 guest 上 `C:\ci\evidence\prechecks.json` 的内容哈希，文件含 nonce 与 LastBootUpTime 等
  运行期证据，每个 run 不同，不是脚本哈希；新 `pre-checks.ps1` 内嵌于 `dee3de9` 二进制）；步骤：
  `net-gateway` exit 0（ping 198.51.100.1 2/2 应答，验证 input ICMP 规则与新 guest 防火墙）、
  `egress-blocked` exit 1（ping 223.5.5.5 2 发 0 收；跑前宿主已确认管理网可达 223.5.5.5）、
  `run-exe` exit 0（`hello-win ok: 10.0.26300 arch=amd64`，asserts 2）。
  事件含 `clone_started`/`destroy_issued`/`destroyed`/`iso_delete_issued`/`iso_deleted`；
  归档 `run artifacts` 下载 sha `e44a87ff…` 与服务端一致，归档内无 `PVEAPIToken=` 原文。

- 终版二进制 `df38c10`（回评修复：步骤脚本 `rm -f`、超时诊断按耗时判定、拒绝 <1s timeout、
  `version.DisplayLine`；sha `b2b0a668…`，前版 `dee3de9` 备份为 `/usr/local/bin/pve-ci.before-final`）
  重部署后复跑 `20261224T003455-hellowin-15c12317`：同样 `passed`；`timings={build:2,boot:71,steps:53,teardown:14}`；
  `cleanup={destroyed:true,isoDeleted:true}`、`checks` 全 true；`preChecksSha=ea282b96…`；步骤
  `net-gateway` exit 0、`egress-blocked` exit 1、`run-exe` exit 0（asserts 2，输出
  `hello-win ok: 10.0.26300 arch=amd64`）；事件含 `clone_started`/`destroy_issued`/`destroyed`/
  `iso_delete_issued`/`iso_deleted`；归档 `run artifacts` sha `25c9b090…` 与服务端一致，无 `PVEAPIToken=`。

## 7. 残余风险（验收时已知并接受，不是未修的缺陷）

验收覆盖的是"按一期设计跑对不对"，下面几条是设计本身留下的边界。每条都写了补偿措施和
什么情况下必须重新评审，运维按"已知会坏"对待（详细运维口径见 `docs/operations.md`）。

| 风险 | 现状 | 补偿措施 | 什么时候必须重新评审 |
| --- | --- | --- | --- |
| 单控制器、单 SQLite，无热备 | 控制器进程或 LXC 挂了 CI 就停 | 每日备份集 + 定期恢复演练（§5、`restore-drill.sh`） | 需要多集群或跨机房时（二期） |
| 串行 lane（一期 `maxParallel=1`） | 一个长 run 拖住整条队列；无优先级与公平调度 | 外部 cron/CI 控制提交节奏；`--queue-deadline` 给排队上限 | 出现"排队时间影响交付"的实际投诉 |
| 一期没有内置调度器 | 夜间回归靠外部触发，触发链不在本仓库保证范围内 | `deploy/scheduler/` 的 v1 链路可复用；文档明确写"由外部调度" | 需要内置调度/优先级时（二期） |
| 构建机走 `lan` 模式且自身防火墙关闭 | 共享开发机在局域网内可被 SSH/RDP；构建 key 与每轮独立目录只降低互相污染 | 测试 VM 单独隔离网段（`vmbr-ci`/`198.51.100.0/24`，默认无出站）；每轮 `net-gateway` + `egress-blocked` 断言实测 | 构建机换到非受控网络，或需要多租户构建 |
| 网关/宿主规则被改动即失去隔离 | 隔离依赖宿主 nftables 与网关转发配置，不是构建机能自证的 | 每轮 run 的 `egress-blocked` 断言；网络资产入仓库（`deploy/network/`）由 `TestNetworkAssetsContract` 固定 | 有人绕过仓库改宿主配置 |
| TLS 自签、无吊销通道 | 证书默认 825 天，没有 CRL/OCSP；泄露只能靠重签 | CA 只落控制器；客户端凭 `--cacert`/`PVE_CI_CACERT` 显式信任 | 需要接入企业 CA 或跨站点互信时 |
| 告警链路自身没有监控 | `pve-ci-watch.timer` 没跑或投递通道坏掉时不会有人知道 | 巡检结果以非零退出码进 journal；`PVE_CI_ALERT_CMD` 的投递失败写进当次 JSON 的 `alertError` | 接入值班系统后，给 timer 存活加外部检查 |
| 审计与归档的脱敏只在写入口径 | `audit_log` 是 append-only，修复前写入的旧行不回填（旧 `target` 可能是原始 IP） | 新写入统一脱敏；清旧行走"备份→重建表"的受控变更 | 需要对外提供审计导出时 |
| v1 账本与 `ci.db` 是两套时点 | `server migrate` 不导入 v1 JSONL 历史；备份仍带 `ledger.jsonl` | 存量 v1 机器自留旧账本；README 附录说明 v1 已退休 | 有人要求"一条时间线看历史结论"时 |
| 无 Windows 客户端 | 状态锁用 POSIX `flock`，Windows 构建直接失败 | 发布产物明确只出 macOS/Linux；文档写明不支持 | 出现真实的 Windows 控制机需求 |

---

## 8. 2026-12-27 无宿主验证（Kiri 容器，Debian 13 + systemd）

生产 PVE 宿主从 12-26 起 sshd/pveproxy 不应答，生产控制器降级停摆，真机项暂时跑不了。这一天把
**不需要 PVE 宿主**的部分在隔离容器里按 `deploy/lxc/install.md` 逐节跑了一遍：Kiri（Docker 兼容
容器引擎）里的 `debian:trixie` + systemd（`is-system-running: running`、无 failed unit）。`install.md` §2.1
的密钥/known_hosts 步骤故意跳过——正是为了让宿主连不上、好验降级态的可见性。装载
`main@bcbfb9b`（含 PR #4 的退休动词收口与 PR #5 的 `degradedReason`）交叉编译的 linux 二进制；
版本串是用 `-ldflags` 标成 `0.1.3` 的（为了与生产控制器同代契约对照，不代表已发布的 0.1.3 提交），
契约号仍是 3。`/etc/pve-ci/default.json` 直接用仓库示例：`sshHost`/`sshPort` 是占位地址
`192.0.2.251` 与 `8164`、`identityFile` 指向容器里并不存在的 `/var/lib/pve-ci/id_ed25519`——宿主必然连不上，
正好用来验降级态的可见性（`degradedReason` 里那句 `Identity file … not accessible` 就是这么来的）。
**这不是生产控制器**，也不替代 §6 的真机矩阵（没有 VM、没有 vmbr-ci、没有宿主 wrapper）——
它只给「纯 HTTP/服务端/runbook」这些本来就不碰宿主的条目补实跑证据。

### 8.1 `install.md` §0–§8 逐节

| 节 | 结果 |
|---|---|
| §0 依赖 / §1-§2 单元与权限（§2.1 密钥/known_hosts 跳过） | `watch.env` 0640 root:pve-ci、`nightly.env` 0600 pve-ci、脚本入 `/usr/local/lib/pve-ci`；`tls.sh` 出 CN=`pveci-sys` + SAN `DNS:pveci-sys,IP:127.0.0.1` |
| §3 | `server migrate` → `schema=6 hmacFingerprint=665ce5d469…`；离线建号 `u_admin` |
| §4 | `systemctl enable --now pve-ci.service` → active；`/readyz`（HTTPS + `--cacert`）回 `degraded:true` + 真实 `degradedReason`（宿主不可达的错误原文，IP 已 `[REDACTED-IP]`）；login / project create / cluster add / config publish / snapshot upload / run submit 全通；降级态 run 停在 `queued`；`run wait --timeout` 超时退 20；队列到点（30m `queueDeadline`）两条 run 结算为 `failed/queue_refused`，`run wait` 退 **22** |
| §4.1 | `systemctl start pve-ci-watch.service` → 单元 exit **20**；`degraded` finding 的 detail 带原因；另一条 `backup_missing`；`watch --require-channel` 退 20 并报 `alert_channel_missing`（验收门有效） |
| §4.2 | runner PAT（`token create --out` 0600 文件、stdout 只回 id）配进 `nightly.env`：`pve-ci-nightly.service` 提交成功、20s 超时退 20；同日重触发收敛到同一 runId（`nightly-20261227` 幂等键）；run 的 `actor` 仍是 `u_admin`（PAT 记铸它的账号，与 docs/usage.md §2.3 一致） |
| §5 | 装 age 收件人后 `pve-ci-backup.service` 成功 → 集合内 `backup.tar.gz.age` + `hmacFingerprint`（目录 0700、文件 0600），`hmacFingerprint` 与 `server migrate` 打印值一致；`restore-drill.sh`（`AGE_KEY=` 加密集）退 0，打印 `hmacFingerprint matches backup set record`，服务自动复位、`/readyz` 正常，旧现场留在 `/var/lib/pve-ci.pre-restore-*` |
| §6 | 升级序列（停服务 → `tar` 快照 → 留 `pve-ci.prev` → 换二进制 → `server migrate`（幂等，schema 仍 6）→ 启动）`readyz=200`；换回旧二进制重启 `readyz=200`（未抬 schema 的回滚路径） |
| §7 对账 | `token revoke --project --id` 后该 PAT 打 `run list` → `unauthenticated (HTTP 401)` → exit 30；`audit --server <url>` 有 `login`（target `[REDACTED-IP]`）、`reconcile_failed`、`submit_run`、`token_created`，整份 JSON 无裸 IP；`UPDATE`/`DELETE audit_log` 被 `audit_log is append-only` 拒 |
| §8 | 卸载命令生效：单元删净、`daemon-reload` 干净；`/var/lib/pve-ci`、`/etc/pve-ci`、`/var/backups/pve-ci` 按文档保留。**一处 runbook 缺陷**：没按 §9 装 `pve-ci-route.service` 时，`systemctl disable --now … pve-ci-route.service` 整条命令 exit 5（`Unit pve-ci-route.service not loaded`），其余单元其实已停已禁用——本 PR 已修（route 拆成独立行并按存在性判断，见 `install.md` §8） |

### 8.2 §6.2 末尾「复评新增/改判的契约码」逐行补证

| 场景 | 期望 | 本轮实测（真实 HTTP，非单测） |
|---|---|---|
| 快照上传 Content-Type 不是 `application/x-tar` | 415 `unsupported_media_type` | **成立**：`POST /v1/source-snapshots`（cookie+CSRF+`X-Project`）带 `application/octet-stream` → 415；换 `application/x-tar` → 201 |
| 快照 tar 结构超限 | 400 `archive_too_large` | **成立**：20001 条目（20 000 上限）的 tar → HTTP 400，CLI exit 30 |
| 提交引用别的项目的 tarSHA | 403 `forbidden` | **成立**：项目 p2 的独立快照 tarSha 拿到 hello-win 提交 → `forbidden: snapshot belongs to another actor (HTTP 403)`，CLI exit 30 |
| 同 IP 连续撞口令超登录速率窗口 | 429 + `Retry-After` | **成立**：并发 16 次 → 13 次 429 `rate_limited`（`Retry-After` 1–3s）；账号锁定 423 + `Retry-After` 300 也实测：同一 (用户名,IP) 连错 5 次后，对的口令同样 423 |
| 认证/存储查询期间 DB 故障 | 500 | **本轮未覆盖；12-28 在生产上补了登录写路径（见 §9.4）**：本轮没能在不改代码的前提下稳定制造查询期 DB 故障——用管道把 `BEGIN EXCLUSIVE` 持住 12s 期间发起登录，等了约 9s 仍回 200，没能确认锁真的覆盖了那次写事务（原因未查）。按代码应能复现：DSN 是 `busy_timeout(5000)` + `_txlock=immediate`（`internal/store/store.go:185`），登录写失败经 `internalErr` 回 500（`internal/server/server.go:651-655`） |

附带：cookie 无 `X-CSRF-Token` 的写请求 → 403 `csrf_required`（§6.2 已有行，复测通过）。

### 8.3 待验清单（生产宿主恢复前列下；12-28 补验见 §9）

1. 真 Windows VM 全程（clone / QGA / guest 断言 / 销毁）
2. `vmbr-ci` 与网关 CT 的网络行为
3. 宿主侧 `pve-ci-host` 强制命令 wrapper 的受限面
4. 生产控制器升级到带 `degradedReason` 的服务端
5. 生产上降级→自动恢复的一次真实观测

**这些没验完不发版。** **2026-12-28 逐项判定**（证据见 §9）：

1. 已关闭：§9.2（12-28 nightly 真 VM 全程 `passed`，含 clone / QGA / guest 断言 / 销毁）。
2. 已关闭：§9.2（同一次 run 覆盖 `vmbr-ci` 网关与 egress 拦截两族断言）。
3. 已关闭：§9.3（selftest 39/39 + 一条放行、四条拒答的真实 ssh 实测）。
4. 发版后动作：升级即验证，不构成发版前置（§9.5）。
5. 已关闭：两条路径都有生产实测——「重启后补关」（12-28 宿主重启，§9.1）与「同进程不重启
   自动清降级」（12-28 在 CT110 上用 blackhole 路由做的两轮演练，§9.1）。

除第 4 项外各项均已关闭；是否发版由维护者判定。

## 9. 2026-12-28 宿主恢复：生产补验与事件收口

12-26 08:28（CST）起生产 PVE 宿主卡死、12-28 11:01（CST）人工重启恢复，整个过程与宿主侧根因
见 `docs/process/2026-12-28-host-wedge-retro.md`。本节记恢复后的生产证据：§8.3 的第 1、2、3 项
已补上（第 5 项的两条路径也在生产上实测过），第 4 项是发版后动作；§8.2 最后一行的 DB 500
补了登录写路径。

### 9.1 降级→恢复（§8.3 第 5 项：两条路径都在生产实测过）

- 12-26 00:31:45Z `reconcile_failed`（`QmList: ssh qm-list failed: exit status 255 (stderr: Timeout, …)`）
  → 12-28 03:02:52Z `reconcile_recovered`，降级 50 小时 31 分。
- 降级的可见性：12-27 12:01:48Z 的一次 watch 运行以 exit 20 报 `degraded` finding（detail 是 0.1.3
  的「server reports degraded=true（宿主对账或后端未收敛）」——没有原因，`degradedReason` 见 main 的
  PR #5，未发版；其余时段没有逐次取样）。
- **这次补关是随宿主重启冷启动的，不是同进程自愈**：宿主 11:01:52 CST 重启，控制器 CT（`onboot: 1`）
  在 03:02:48Z 起，`pve-ci.service` 在 03:02:49Z 冷启动（`ExecMainStartTimestamp` 03:02:49Z、
  `NRestarts=0`）；`mirror_probe` 只在 server 启动时写一次，它出现在 03:02:50Z；03:02:52Z 新进程
  首轮收敛成功，按审计里未关的事故补 `reconcile_recovered`（`internal/worker/worker.go:851-855` 的
  「重启后补关」分支）。
- **同进程不重启的自动清降级也在生产上观测到了**（12-28 在 CT110 内两轮演练，进程未重启）。命令序列
  如下——这是复评后加固的版本（探针命令里的 `2>/dev/null` 去掉、加失败提示与 `NOT seen` 分支；`trap` 行仍带
  `2>/dev/null`）；12-28 实跑的早期
  写法除这几点外相同，第 1 轮当时是分两次执行、中间等了约 3 分钟（≈3 个收敛 tick；审计 205/206 相隔
  3 分 02 秒，撤除时刻当时没打秒级点），
  四条打点在新旧两版里都对得上。占位符取值：`<pve-host-ip>` 是 `default.json` 里 `sshHost` 的
  **IP 形式**（`ip route add blackhole` 不接受主机名）；`<controller>` 与本文件 §6 开头 `--server`
  用的是同一个值，且必须与证书
  CN/SAN 一致，否则 curl 会在 TLS 层就失败——`deploy/lxc/tls.sh:6,18` 默认只签
  `DNS:$(hostname -f),IP:127.0.0.1`，本环境当初另把控制器 IP 写进了
  SAN（`openssl x509 -in /etc/pve-ci/server.crt -noout -ext subjectAltName` 可查），所以这里能用
  `addr` 的主机部分；探针打 `/readyz`、不需要凭据。两轮都在 **PVE 宿主上以 root 执行**——注意这**不是**
  `install.md` §2.1 那条连通性命令的身份：那条走的是宿主上的受限 wrapper 账号（`pve-ci@…` 只能跑动词表，
  登进去执行不了 `pct`）；宿主 root 会话由维护者自己的运维通道取得（控制台、或既有的 root ssh 配置），
  `deploy/pve-host/README.md` 的宿主侧步骤同样以「以 root 在宿主上」为前提。`pct exec 110` 把命令投进
  控制器 CT；先确认 CT 里有 `curl`（`install.md` §5 提醒最小化 Debian 模板常缺 curl）。渲染后直接复制
  代码块即可执行；若你从 markdown 源里抄，记得去掉行首那两空格——heredoc 的结束标记必须顶在第 0 列：

  ```sh
  # 第 1 轮（只验审计顺序）：加路由，等约 3 分钟（≈3 个收敛 tick）再显式撤掉（这一轮没靠 trap）。
  # 当时是手工分两次执行、间隔未逐秒记录；这里写成 sleep 180 只是为了整块可照抄、量级与当时一致，
  # 不是当时的原始命令——撤掉路由后还要再过若干个收敛 tick 才落 reconcile_recovered（这是推断：当时的
  # 撤除时刻没打点，只能看出 205→206 相隔 3 分 02 秒，具体几个 tick 无从拆分）。
  pct exec 110 -- ip route add blackhole <pve-host-ip>/32
  sleep 180
  pct exec 110 -- ip route del blackhole <pve-host-ip>/32

  # 第 2 轮（带秒级打点：注入 → 观察 → 撤除 → 观察，一条 bash 在 CT 内跑完）
  bash -s <<'OUTER'
  pct exec 110 -- bash -c 'probe(){ curl -s --max-time 3 --cacert /etc/pve-ci/server.crt https://<controller>:8165/readyz; }
  trap "ip route del blackhole <pve-host-ip>/32 2>/dev/null" EXIT
  t0=$(date -u +%s)
  ip route add blackhole <pve-host-ip>/32
  echo "add            $(date -u +%FT%TZ)"
  seen=0
  for i in $(seq 1 90); do
    s=$(probe) || { echo "probe failed (TLS? curl missing?) $(date -u +%FT%TZ)"; break; }
    case "$s" in *\"degraded\":true*) echo "degraded-seen  $(date -u +%FT%TZ) after $(( $(date -u +%s) - t0 ))s"; seen=1; break;; esac
    sleep 1
  done
  [ "$seen" = 1 ] || echo "degraded NOT seen in 90 probes"
  ip route del blackhole <pve-host-ip>/32
  echo "del            $(date -u +%FT%TZ)"
  t1=$(date -u +%s); seen=0
  for i in $(seq 1 90); do
    s=$(probe) || { echo "probe failed $(date -u +%FT%TZ)"; break; }
    case "$s" in *\"degraded\":false*) echo "recovered-seen $(date -u +%FT%TZ) after $(( $(date -u +%s) - t1 ))s"; seen=1; break;; esac
    sleep 1
  done
  [ "$seen" = 1 ] || echo "recovery NOT seen in 90 probes"
  '
  OUTER
  ```

  两个 `NOT seen` 分支都不是「没自愈」的判据，但要先分清是哪一条，查的东西不一样。**degraded 那条**先
  确认注入有没有生效：`pct exec 110 -- ip route show type blackhole` 应列出 `blackhole <pve-host-ip>`
  （`ip route add` 时写的 `/32` **不回显**，但那是 iproute2 的打印行为、不是内核把前缀缩了——12-28 在
  CT110 用 `ip netns add` 建的一次性命名空间里实测：`blackhole 192.0.2.5/32` 打出来是 `blackhole
  192.0.2.5`，IPv6 的 `blackhole 2001:db8::5/128` 同样不印 `/128`；而 `ip route get 192.0.2.5` 报
  `Invalid argument`（命中黑洞）、`ip route get 192.0.2.6` 报 `Network is unreachable`（不命中），
  说明前缀功能上仍是 32）。没有这一行就是没加上（注意这条命令即使没有任何 blackhole 路由，退出码也仍是
  0，别拿退出码当「有条目」——同 `docs/operations.md` §1 里 journalctl 那条坑）。
  **这条检查必须在块还跑着、`ip route del` 之前做**（另开一个会话执行，或把这条 `show` 插到块里那行
  `ip route del` 之前）。块体本身在 degraded 循环一结束就自动撤路由（`echo "del …"` 紧接其后），等它整块
  跑完再查必然是空表——那会被误读成「路由压根没加上」，而实际是正常撤除。想事后核对，只能看块自己打出的
  `add`/`del` 两行时间戳，或查审计里那次 `reconcile_failed`→`reconcile_recovered` 配对。
  路由确实生效而 `/readyz` 的 `degraded` 仍是 `false`，再查 `pve-ci audit --server <url>` 有没有
  `reconcile_failed`（`internal/worker/worker.go:828`）。
  **recovery 那条**才是「再等等」：观察循环是 90 次 × 1 秒（约 100 秒），而恢复可能要过若干个 tick
  （见上面的推断说明，没逐秒拆过），真打出来就再等 1~2 分钟查 `pve-ci audit --server <url>` 有没有
  `reconcile_recovered`。本次实跑没走到这两条分支（degraded 在 53 秒、recovered 在 63 秒被看到）。
  读这两行还有个坑：两个循环在 `probe` 失败时会提前 `break`，随后照样打印 `… NOT seen in 90 probes`
  ——那句只是「没看到目标状态」的兜底文案，真打出来时**别按 90 次去算时长**，先看它前面有没有以
  `probe failed` 开头的行（degraded 那条带 `(TLS? curl missing?)` 后缀，recovery 那条只有时间戳，别按
  带后缀的那句字面去找第二条）；有就说明探针本身已经不通（证书、curl 缺失或 `/readyz` 换了形状），
  跟降级有没有发生是两件事。

  第 2 轮的输出：`add 2026-12-28T09:38:11Z`、`degraded-seen 2026-12-28T09:39:04Z after 53s`、
  `del 2026-12-28T09:39:04Z`、`recovered-seen 2026-12-28T09:40:07Z after 63s`。**53/63 秒是一个收敛
  tick**（`pve-ci server --reconcile-interval` 默认 1 分钟，`internal/worker/worker.go:174-188` 按它
  节流），不是「收敛周期 + ssh 超时」：黑洞路由让 `connect()` 在系统调用层立刻返回 EINVAL（审计原文
  `ssh: connect to host … port 8164: Invalid argument`），压根走不到 ssh 自己的超时
  （`internal/pvetransport/ssh.go:66-70`）。真实宿主卡死是另一种形状（TCP 能建连、banner 不发），
  12-26 那次从宿主停止写日志（08:28:18 CST = 00:28:18Z）到 `reconcile_failed`（08:31:45 CST =
  00:31:45Z）实测 **3 分 27 秒**。**别用 ssh 旗标去推算这个数**：`internal/pvetransport/ssh.go:66-70`
  用 `-o` 传 `ConnectTimeout=10`，OpenSSH 的 `ssh_config(5)` 手册页写明它同时覆盖建连**与**初始握手/
  密钥交换——仓库里没有 `ssh_config` 文件，本部署也不靠它生效（手动按 `install.md` §2.1 或 §9.3 那条
  `ssh -i …` 复现时没带 `-F`，读的是运行者自己的 ssh_config，命令行 `-o` 优先）。这 3 分 27 秒里 ssh
  到底占多久**没有测过**，`ServerAliveInterval=30`×`ServerAliveCountMax=3` 要连上并通过认证后才生效、
  这种形状到不了那一步。所以别把旗标求和与它比大小，也别拿它当上限——08:28:18 是宿主最后一条正常日志、
  不等于 ssh 开始失败
  的时刻，中间还夹着 1 分钟一轮的节流；而且收敛这条链没有 per-call 截止（`internal/worker/reconcile.go:56-61`
  直接用调用方 ctx、`internal/pvetransport/ssh.go:37-43` 的 `exec.CommandContext` 只跟 ctx）。
  所以既别拿 53 秒当事故可见延迟的下限，也别把任何旗标和当成上限，按实测值留余量。
  审计随之新增 `reconcile_failed` 09:30:54Z / 09:39:04Z 与 `reconcile_recovered` 09:33:56Z /
  09:40:06Z（`audit_log.id` 205/206、207/208；`pve-ci audit --server <url>` 不回 id 字段，取 id 要在 CT 里
  以库属主身份只读打开：`sudo -u pve-ci sqlite3 -readonly /var/lib/pve-ci/ci.db "SELECT id,at,action,result
  FROM audit_log WHERE action LIKE 'reconcile%' ORDER BY id DESC LIMIT 10;"`——降权是重点，
  `-readonly` 只是把「只读」写明在命令里：实测 CT110 的 sqlite 3.40.1 下 `-readonly` 与
  `file:…?mode=ro` 行为一致，都 rc=0 并会重建 `-shm`，所以别把换写法当成省风险的办法）；
  全程 `MainPID=142`、`NRestarts=0`、
  `ExecMainStartTimestamp` 仍是 03:02:49Z。同进程自愈另有单测
  `internal/worker/resilience_test.go:40` `TestRunOnceSkipsRoundOnReconcileErrorAndRecovers`
  （断言降级轮不认领、`reconcile_failed` 一条、恢复一条、恢复后认领排队的 run）。
- 照搬这条演练前先满足下面四条，缺一件就别在生产上做：
  1. **车道空闲**：黑洞是按宿主 IP 下的，正在跑的 run 对宿主的每次调用都会失败，一次好回归会被打成
     `infra_failed`；排队中的 run 也会在演练窗口里被暂停认领。本次执行前查过
     `select id,state,started_at from runs` —— 最后一个 run `20261228T023418-hellowin-7462b91d`
     已于 03:06:11Z `done`，演练窗口 09:30:54Z–09:40:07Z 内没有任何 started/running 的 run。
  2. **没有走宿主那个 IP 的远端挂载**：黑洞不止拦 ssh——CT 内自己挂的远端目录只要走这个地址也会挂住。
     本部署是宿主侧 `mp0` bind 挂载（`install.md` §5），本地路径、不经网络，所以这次没踩到这条。换环境
     照抄前先查，**要在控制器 CT 里查、不是在宿主上查**（远端挂载在 CT 自己的 mount namespace，宿主上跑
     同样的命令查的是宿主那张表，会假绿）。三条判据叠着用，单独哪一条都会漏——
     **① 按地址找**：`pct exec 110 -- grep -F "<pve-host-ip>" /proc/self/mountinfo`，非空就说明有挂载走
     那个 IP，别在生产上做这条演练。两条口径要写清：它是**子串**匹配，宿主 IP 是 `192.0.2.5` 时
     `192.0.2.55:/vol` 那行也算命中（CT110 上用合成行实测 `-F` 命中 2 行、`-Fw` 命中 1 行；方向保守，
     宁可多停，要严格就换 `-Fw`）；而且它**只认挂载源里出现那个 IP 的情形**——源写成主机名的（`nfs`/`nfs4`
     的 `host:/export`、glusterfs 的 `gluster1:/vol`、ceph 的 `node1:/rbd`）抓不到，得先把主机名反解成地址
     再比。lustre 比较特殊：挂载设备串按 Lustre 手册是 `<MGS NID>:/<fsname>`，NID 语法是
     `<ip|hostname>@<network>`（如 `192.0.2.5@tcp:/lustre`、也允许主机名形式），所以 **IP 形态的 NID 这条
     能命中**、写成主机名的才逃；但 NID 在 mountinfo 的源字段里被 `mount.lustre` 改写成什么形态我没查到
     成文依据（手册与常见文档都没写 mountinfo 表示），**别把这条当保证**，lustre 一律靠 ②③ 交叉。
     **② 按文件系统类型扫**（别拿整行 grep 凑，挂载点里出现 `fuse` 不算）：
     `pct exec 110 -- awk '{for(i=1;i<=NF;i++) if($i=="-") print $(i+1), $5}' /proc/self/mountinfo`
     ——`-` 后第一个字段是类型，第 5 列才是挂载点（第 4 列是挂载在源文件系统内的 root，lxcfs 那些行两者
     恰好一样、看着没错，tmpfs 的 `/.lxc-boot-id` 对 `/proc/sys/kernel/random/boot_id` 就露馅了）。列出来
     后看有没有走网的类型：`nfs`/`nfs4`/`cifs`/`smb3`/`virtiofs`/`9p`/`fuse.sshfs`，以及
     `ceph`/`glusterfs`/`fuse.glusterfs`/`lustre`。`smb3` 是真存在的类型名（man8 `mount.cifs` 写明 `mount.smb3`
     传的文件系统类型就是 `smb3`，kernel 4.18 起），`cifs` 仍是常见那个，两个都要看。glusterfs 也**要连着
     `fuse.` 前缀一起看**：走 FUSE 客户端（`/sbin/mount.glusterfs`）时 mountinfo 里的类型是
     `fuse.glusterfs`，形态就是本机那 10 行 `fuse.lxcfs` 那种「`fuse.<程序名>`」——**这条是按 FUSE 的命名
     惯例推的，本部署没有 glusterfs 实例可核**。**这张表是按内核与手册页写的，本部署一个都核不了**：
     CT110 的 `/proc/filesystems` 里这些网络类型全没有（12-28 实测，registered 的只有 ext2/ext3/ext4、
     btrfs、xfs、zfs、squashfs、vfat、ecryptfs 这类本地/块设备文件系统，加 sysfs/proc/tmpfs/ramfs/
     devtmpfs/cgroup/debugfs 等虚拟类与 `fuse`/`fuseblk`/`overlay`/`autofs`/`rpc_pipefs`），说明对应模块
     在这台机器上根本没注册——换到你自己的 CT 上先拿 ③ 交叉一遍，别只信表里的名字。CT110 上这条会连打
     10 行 `fuse.lxcfs`（LXCFS 挂在 `/proc/*`、`/sys/*` 下，与宿主网络无关，按上面的清单不算命中，
     但别被它的条数吓到）。
     **③ 按挂载源的形状扫**，这条不依赖你认不认识类型名：网络挂载的源普遍带 `:`（`host:/vol`、ceph 的
     `fsid:/path`、lustre 的 NID）或 `//`（cifs 的 `//srv/share`）——
     `pct exec 110 -- awk '{for(i=1;i<=NF;i++) if($i=="-") if (index($(i+2), ":") > 0 || index($(i+2), "//") > 0) print $(i+1), $(i+2)}' /proc/self/mountinfo`，
     CT110 实测 0 命中（本地行的源是 `/dev/mapper/pve-vm--110--disk--0`、`lxcfs`、`none`、`udev` 这一类）。
     两个坑：别把它简化成 `grep ":" /proc/self/mountinfo`——每行的 major:minor 字段本来就含冒号（如
     `0:46`），那样每行都算命中；而 `9p`/`virtiofs` 的源写的是标签或路径（本机没有实例可核，按内核文档的
     写法讲），不含上面两个形状时还得靠 ② 兜。
     ②③ 的解析可以**先拿合成行自检**再上生产查——本机没有网络挂载时，这两条 awk 的空输出分不清「没有」
     还是「我写错了」：
     `f=$(mktemp); printf '%s\n' '433 423 0:46 /proc/cpuinfo /proc/cpuinfo rw,relatime - fuse.lxcfs lxcfs rw' '120 61 0:45 / /mnt/nfs rw,relatime - nfs4 192.0.2.9:/vol rw' '121 61 0:46 /vol /mnt/gl rw,relatime - fuse.glusterfs gluster1:/vol rw' '122 61 0:47 / /mnt/cifs rw,relatime - cifs //srv/share rw' > "$f"`
     然后把上面两条 awk 的 `/proc/self/mountinfo` 换成 `"$f"`。**这三步要在同一层 shell 里连着执行**：先
     `pct exec 110 -- bash` 进 CT，跑上面那条 setup，再跑**去掉 `pct exec 110 --` 前缀**的两条 awk，完事
     `rm -f "$f"`。别在宿主建文件、再带 `pct exec` 跑 awk——`"$f"` 在宿主那层就展开了，CT 里没有这个文件：
     CT110 的 mawk 报 ``awk: cannot open <路径> (No such file or directory)``、宿主 gawk 报
     ``awk: fatal: cannot open file `<路径>' for reading: No such file or directory``（gawk 用**反引号 +
     单引号**成对裹路径，mawk 完全不裹；逐字对照报错文本时会差在这一个字符上），**两边措辞不同但都 exit 2**。
     12-29 两侧各量两次：字节用 `awk 1 <不存在路径> 2>&1 | cat -A`（注意这条取到的是 `cat` 的退出码，
     别拿它当 rc），退出码另用不带管道的 `awk 1 <不存在路径> >/dev/null 2>&1; echo $?` → 宿主 gawk 5.2.1
     与 CT110 mawk 1.3.4 都回 **2**，不是静默空输出；反方向（CT 里建、回宿主跑）同样对不上。
     12-28 在 CT110 的 **mawk 1.3.4**
     上实测（三步连着在 CT 内跑）：
     ② 打四行 `fuse.lxcfs /proc/cpuinfo`、`nfs4 /mnt/nfs`、`fuse.glusterfs /mnt/gl`、`cifs /mnt/cifs`；
     ③ 打三行 `nfs4 192.0.2.9:/vol`、`fuse.glusterfs gluster1:/vol`、`cifs //srv/share`（本地那行不命中）。
     拿不到这两组形状就是解析没对，别急着把生产上的空输出当「没有远端挂载」。
     最后两条边界：先确认 CT 里这个文件读得到——`pct exec 110 -- sh -c 'wc -l < /proc/self/mountinfo'`
     要有行数（注意 `<` 必须放在 CT 内执行的那层，写在 `pct exec …` 后面会被宿主 shell 先接走）；文件读不到时
     `grep` 以 exit 2 结束，空输出既可能是「没有远端挂载」也可能是「没读到内容」，分不清就别动手。
  3. **痕迹删不掉**：`audit_log` 有 append-only 触发器（`internal/store/schema.sql:166` 的
     `audit_log_no_delete`），演练必然在审计里留下与真事故同形的 `reconcile_failed` 行，只能靠
     `detailJson.error` 区分（演练 `Invalid argument` / 宿主真坏 `Timeout`）——本条就是为此而写的登记。
     若环境配了告警投递，演练不会造成长时间静音：`pve-ci watch` 每 5 分钟一跳
     （`deploy/lxc/pve-ci-watch.timer`），只有某一跳正好落在降级窗口内才投一条，同一次持续故障按
     `--repeat`（默认 6 小时，`cmd/pve-ci/watch_cmd.go:26,62`）去重（`:165-174`）；窗口结束后下一跳读到
     `ok`，`LastStatus` 随之翻回去（`:201`），之后的新故障照常立刻再投。真实代价是审计里多两对同形行，
     以及窗口内那段故障与演练共用同一条 finding。
  4. **收尾不能只靠 trap**：实测两处 bash 在收到 SIGHUP / SIGTERM 时**会**执行 `trap … EXIT`——CT110 的
     bash 5.2.15 与宿主的 bash 5.2.37，各跑「阻塞在 `sleep 30`」和「空转 `while :; do :; done`」两种形态，
     判据是 trap 往标记文件里追加的那行 `EXIT-RAN`（退出码 129 / 143 本身只证明死于信号，不证明 trap
     跑过），四种组合都写了标记。但被 `kill -9`、OOM 杀掉或容器重启时任何 trap 都不跑，POSIX 也只保证
     `exit` 时跑——所以收尾要显式再跑一遍 `ip route del blackhole <pve-host-ip>/32`，并用
     `ip route show | grep blackhole` 确认无残留（本次两轮都这样收尾，均无残留）。
- 降级期间提交的 run 在 `queueDeadline`（30 分钟）内等到恢复就被认领（见 9.2）；没等到的两次按
  `queue_refused` 结算：`20261226T023454-hellowin-164b29c1`（02:34:54Z 提交 → 03:05:30Z 结算）、
  `20261227T023118-hellowin-a7edba2a`（02:31:18Z → 03:01:27Z）。

### 9.2 真 Windows VM 全程 + `vmbr-ci`/网关（§8.3 第 1、2 项）

- 12-28 的 nightly 提交 `20261228T023418-hellowin-7462b91d`（02:34:18Z，actor `u_admin`，幂等键
  `nightly-20261228`——`PVE_CI_NIGHTLY_SRC` 不是 git 检出，走 `deploy/lxc/nightly.sh` 的按日回退键）
  在降级期排队；恢复同一秒被认领（startedAt 03:02:52Z），03:06:11Z **passed**。被认领时
  （03:02:52Z）距 deadline（03:04:18Z）只余 86 秒，这次赶上恢复是运气。
- verdict：`evidence:this-run`、`cachedFromRunId:null`、`bootId 20261228030359`、
  `hashReconcile/preChecks/teardown` 全 true、`cleanup.destroyed:true isoDeleted:true`；
  步骤 `net-gateway` 5.8s（exit 0）、`egress-blocked` 8.6s（exit 1 是该步的通过条件：出站被拦住）、
  `run-exe` 28.4s（asserts 2）；timings build 15 / boot 71 / steps 52 / teardown 13 s。
  一次 run 同时覆盖了真 VM 的 clone/QGA/guest 断言/销毁与 `vmbr-ci` 网关、egress 拦截两族断言。

### 9.3 宿主侧 `pve-ci-host` 强制命令 wrapper 的受限面（§8.3 第 3 项）

- 宿主上以 root 跑 `deploy/pve-host/selftest.sh 950`：stdout 只有一行汇总
  `selftest: 39 passed, 0 failed`（即 `39 passed, 0 failed`），rc=0（12-28 11:43:25Z 复跑）。其中 sudoers
  `env_keep SSH_ORIGINAL_COMMAND` 这一条**确实跑了并通过**：该用例带一个守卫块——`runuser` 命令与
  `pve-ci` 账户两个条件都满足才执行，否则走 SKIP 分支打印 `selftest: SKIP sudoers env_keep check …`；
  成功走 `pass` 计数、失败打印 `FAIL: sudoers env_keep …`。这次输出里既没有 SKIP 行也没有 FAIL 行，
  所以它走的是 pass 分支。各动词正负向、镜像/ISO 往返同样在这 39 条里。selftest 里的 `exposure-probe`
  只有一条「8.8.8.8 网段外拒绝」；缺路由的失败关闭在 Go 契约测试里
  （`internal/pvetransport/scripts_contract_test.go:325` 的 `no-route-fails-closed`，父用例
  `TestWrapperExposureProbeFailsClosed`），不在 selftest 里
  ——`deploy/pve-host/README.md` 原先的说法已同步改。
- 从控制器容器以 `pve-ci` 账户走真实 ssh（authorized_keys 是
  `command="sudo /usr/local/sbin/pve-ci-host",restrict,from="<控制器地址>"`，见
  `deploy/pve-host/authorized_keys.example:4`），
  一条放行 + 四条拒答：`qm-list` → rc 0 返回 `qm list` 表格（放行）；`id` → rc 65 `unknown verb: id`；
  `qm-list; id` → rc 65 `bad verb`；`cat /etc/shadow` → rc 65 `bad verb`；空命令 → rc 65 `missing verb`。
  可照抄的探针（在 CT 内以 root 执行，`<pve-host-ip>` 取宿主 IP；`rc` 是 ssh 透传 wrapper 的退出码）：

  ```sh
  S=(ssh -i /var/lib/pve-ci/id_ed25519 -o IdentitiesOnly=yes -p 8164 -o BatchMode=yes
     -o UserKnownHostsFile=/etc/pve-ci/known_hosts -o StrictHostKeyChecking=yes pve-ci@<pve-host-ip>)
  for v in qm-list id 'qm-list; id' 'cat /etc/shadow'; do
    runuser -u pve-ci -- "${S[@]}" "$v" </dev/null; echo "rc=$?"
  done
  runuser -u pve-ci -- "${S[@]}" </dev/null; echo "rc=$?"   # 空命令
  ```

  每行都带 `</dev/null`：wrapper 会先读 stdin 当参数块（`deploy/pve-host/pve-ci-host:222-231`），
  不关就会一直等输入。

### 9.4 DB 故障 → 500（补 §8.2 最后一行：登录写路径）

先说前置：这是**生产库**，做之前 `pve-ci run list --project <p>` 确认没有 queued/running 的 run——
认领、状态迁移、快照落账写的是同一个 `ci.db`（`internal/store/store.go:185` 的 DSN 是
`busy_timeout(5000)` + `_txlock=immediate`），持锁窗口里正在推进的 run 会拿到 `SQLITE_BUSY`。本次
执行时最后一个 run 已在 03:06:11Z 结束，窗口内无 run。

持锁用 **`sudo -u pve-ci`**——规则是「要打开**生产** `ci.db` 的诊断就降权到库属主」：状态目录
`/var/lib/pve-ci` 是 `pve-ci:pve-ci 0700`，这个权限本来就是**为库属主设的**，降权后照样读得到，
不需要也不该换成 root（`install.md` 建目录那步就是 `install -d -o pve-ci -g pve-ci -m 0700`）。
理由是**最小权限**而不是某个具体的坏法：诊断只需要读，就不该动用能写整个状态目录的身份；而 sqlite
打开 WAL 库时要能把 `-shm` 映射成可写（`deploy/lxc/pve-ci-backup.service:24-25` 为这件事专门写过——
只给读权限会让备份静默失败）。顺带把两个我原先写错的说法改掉：一是「root 打开会把 `-shm`/`-wal`
留成 root 属主」——不成立，而且是 sqlite 有意防的事（机制见下一段），所以这条不作为降权的理由；
二是仓库并非「所有只读诊断都降权」——
`deploy/lxc/restore-drill.sh:72,108` 的 root `sqlite3` 读的是**备份集副本**、不是生产库，
仓库里以库属主身份跑库操作的例子是 `deploy/lxc/restore-drill.sh:88` 的 `sudo -u pve-ci … server migrate`。

`-shm`/`-wal` 属主这件事的实测与出处（版本相关，别当通用结论）：CT110 上 `sqlite3 :memory:
"SELECT sqlite_version();"` 回 **3.40.1**（`dpkg -l sqlite3` 是 `3.40.1-2+deb12u2`，CT110 为 Debian 12
bookworm）。上游 `src/os_unix.c` 在这个
版本里就有 `robustFchown()`（:558，函数体 `return osGeteuid() ? 0 : osFchown(fd,uid,gid);`——只在 euid
为 0 时才动手），两个调用点：`:4678` 打开 `-shm` 后按主库的 `st_uid`/`st_gid` 回 chown，旁边的注释写着
「If this process is running as root, make sure that the SHM file is owned by the same user that owns the
original database. Otherwise, the original owner will not be able to connect」；`:6260` 对 WAL 与
主库 journal 做同样的事。所以 root 打开既有的库不会把 `-shm`/`-wal` 留成 root 属主，这是实现意图而不是
巧合。我在这台机器上按这个语义复现过（CT110 内以 root 跑，12-28 15:04Z 实跑，跑完目录自己删干净）：

```bash
# 关键一步：临时目录要由 pve-ci 建。root 的 `mktemp -d` 出来是 700 root:root，下一行降权建库会直接
# 报 `unable to open database file`（同一台机器上实测），复现就会停在第一步。
d=$(runuser -u pve-ci -- mktemp -d)
runuser -u pve-ci -- sqlite3 "$d/t.db" \
  "CREATE TABLE a(x); INSERT INTO a VALUES(1); PRAGMA journal_mode=WAL;" >/dev/null
rm -f "$d/t.db-shm" "$d/t.db-wal"        # 上一步关连接后这两个本来就已消失，这里只是把起点钉死
{ echo "SELECT count(*) FROM a;"; sleep 8; echo ".quit"; } | sqlite3 "$d/t.db" >/dev/null &
bg=$!                                    # 慢 stdin 把 root 会话挂住；$! 是这条后台管道的 PID
sleep 2
kill -0 "$bg"                            # 存活判据：采样时必须还活着，否则那组读数不作数
stat -c '%U:%G %n' "$d"/t.db*            # 实跑：t.db、t.db-shm、t.db-wal 全是 pve-ci:pve-ci
touch "$d/rootfile"
sqlite3 "$d/root.db" "CREATE TABLE z(x)"
stat -c '%U:%G %n' "$d/rootfile" "$d/root.db"   # 实跑：两条都是 root:root
wait
rm -f "$d"/t.db* "$d"/root.db* "$d/rootfile"
rmdir "$d"                               # 只删空目录；删不掉就说明还有别的东西，别顺手改成 rm -rf
```

`stat` 那两行的对比说明 chown 只发生在 sqlite 走上面那两个调用点的地方，不是目录继承来的。两点边界：
早先我改用 `.shell sleep` 想把会话挂住，那是错的，但**错因我上一稿写宽了**——既不是「3.40.1 不执行单参数串
里的 dot 命令」，也**不是版本差异**，变的只有写法形态。12-28 在 CT110（sqlite 3.40.1）按三种形态重测
（三组都指向同一个临时库 `$db`，建库与收尾就是这两行，别把它当已存在的路径：
`d=$(mktemp -d); db="$d/t.db"; sqlite3 "$db" "CREATE TABLE a(x); INSERT INTO a VALUES(1),(2);"` →
跑完 `rm -f "$db"` 再 `rmdir "$d"`；macOS 那次同构，只是先 `cd "$(mktemp -d)"` 再建 `./t.db`，收尾是
`rm -f ./t.db` + `rmdir` 那个目录）：
`sqlite3 "$db" ".shell echo A" ".shell echo B"`（每个 dot 各占一个参数）回显 `A`、`B`，rc=0；
`sqlite3 "$db" ".shell echo S"`（整串就一条 dot）同样执行，rc=0；只有把 dot 跟在 SQL 后面写成
`sqlite3 "$db" "SELECT 1; .shell sleep 3"` 才报 `Error: in prepare, near ".": syntax error`、rc=1。
本机 macOS 的 sqlite **3.51.0** 上把同样三种形态各测一遍（12-29 复测，建库口径同上）：两个 dot
各占一个参数 → 回显 `A`、`B`，rc=0；整串一条 dot → 执行，rc=0；跟在 SQL 后面混写 → 报同一条
`Error: in prepare, near ".":
syntax error`、rc=1（那一次混写用的是 `SELECT count(*) FROM a`，结果行 `2` 先打出来，dot 那步才失败）。
两个版本 × 三种形态六格表现一致，**别把它记成版本行为**。我当初踩的就是最后这种混写形态（机制上像是 dot 只在
整行以 `.` 开头、前面没有 SQL 时才被 shell 分发——**这句是从上面三组结果推的，没去核 sqlite 源码**）。
所以那几组读数没有存活判据，得换成上面这种慢 stdin；另外
「root 只读打开会重建 `-wal`」这句我删掉了，
当时只删了 `-shm`、读到的 `-wal` 是上一步读写会话留下的，不能作为只读路径的结论（要给只读路径下结论，
得先同时删掉 `-shm` 与 `-wal` 再开一次只读会话——本轮没做，就不写）。
可执行的结论不变：**读生产库用 `sudo -u pve-ci sqlite3 -readonly`**。`-shm` 属主不再是降权的理由
（上面那段有实现依据），但 `-readonly` 仍然要带——它挡的是写路径，不是属主；而 root 打开生产库这件事本身
没有必要做（§9.1 取审计 id 的只读查询也是这个口径）。

```sh
sudo -u pve-ci sqlite3 /var/lib/pve-ci/ci.db   # 交互里执行 BEGIN IMMEDIATE，再 .shell sleep 30
```

`BEGIN IMMEDIATE` 后用 `.shell sleep 30` 持有写事务：持锁的约 30 秒里，把 store 写错误上抛的写请求
（如登录）会等满 `busy_timeout(5000)` 后失败、由 `internalErr` 回 500；sqlite3 退出时未提交事务自动
回滚，不留脏数据。持锁 1 秒后发（`--cacert` 指向 `/etc/pve-ci/server.crt`，与 `install.md` §2 客户端
首次连接的写法一致，别用 `-k`——`-k` 会把「证书没验证」和「服务回 500」混成一件事；主机名要用与证书
CN/SAN 一致的那个：`deploy/lxc/tls.sh:6,18` 默认签 `CN=$(hostname -f)`、`subjectAltName=DNS:$CN,IP:127.0.0.1`，
所以照抄时优先用 `hostname -f` 或 `127.0.0.1`，填一个不在 SAN 里的地址会先撞 x509、拿不到要验的 500。
本环境当初把控制器 IP 也写进了 SAN（`openssl x509 -in /etc/pve-ci/server.crt -noout -ext subjectAltName`
回 `DNS:…, IP:<controller-ip>, IP:127.0.0.1`），所以下面这条用 IP 也通——动手前先查自己那份的 SAN。
请求体走 0600 临时文件，口令不进 `ps` 可见的 argv）：

```sh
umask 077
body=$(mktemp) && trap 'rm -f -- "$body"' EXIT
read -rs -p 'admin password: ' pw && printf '{"name":"admin","password":"%s"}' "$pw" >"$body"
curl --cacert /etc/pve-ci/server.crt -X POST https://<hostname -f>:8165/v1/login \
     -H 'Content-Type: application/json' -d @"$body"
```

→ **HTTP 500** `{"code":"internal","message":"internal error"}`，用时 5.26s；`server.log`（在
`/var/lib/pve-ci/logs/`）记 `login /v1/login: database is locked (5) (SQLITE_BUSY)`；锁释放后再登录
200（0.26s）。这段要**在有 tty 的容器 shell 里直接执行**（交互路径：`ssh -tt <pve-host>` 上去后
`pct exec 110 -- bash`，或 `pct enter 110`；**`pct exec` 没有 `-i` 选项**，写成 `pct exec -i 110 -- …`
会被 pct 自己拒掉——宿主实测 `400 unable to parse option`、exit 255）。要点是 **tty 由最外层那条 ssh
决定**，pct 两个子命令都只继承 stdin：非交互 `ssh host '…'` 进去 `tty` 回 `not a tty`；单 `-t` 在本地
stdin 不是终端时**压根不分配 pty**（先回 `Pseudo-terminal will not be allocated because stdin is not a
terminal.`，进去照样 `not a tty`）；要脚本化强制分配得写 `-tt`，那样才拿到 `/dev/pts/N`（12-29 三种投法
都实测过）。`pct enter 110` 与 `pct exec 110 -- bash` 在这点上没区别：**pct 这两个子命令都不自建 pty**，
只把外层 stdin 接进去——外层没 tty 时，进去 `tty` 就是 `not a tty`。脚本从管道喂进去两边都能执行
（`pct enter` 也吃管道，退出码按最后一条命令走：喂 `exit 0` 回 0、喂 `exit 7` 回 7，12-29 实测；别用裸
`exit` 判成败，它继承的是上一条命令的码），要脚本化一律写 `pct exec 110 -- bash`，语义更直白。
下面两条真实坏法要避开：一是从宿主 `pct exec 110 -- bash -c '…'` 或非交互 ssh 投进来，**没有 tty** → `read -rs`
立刻读到 EOF、返回非零 → 后面的 `printf` 不执行 → 请求体是 0 字节 → 服务端在解码那步就失败，回
**400 `bad_request`**（`internal/server/server.go:534-541` 的 `rejectJSON`）而不是要验的 500——
401 `bad_credentials` 只在 JSON 结构合法、口令不对时才出（同文件 `login` 的 `ErrBadCredentials` 分支），
所以认错的码是 400，别照着 401 去怀疑 tty 那条判断；二是为了让它能远程执行而把口令**内插进脚本串**，
那才会进 `bash` 的 argv（`ps` 可见）和 shell history。上面这段的
请求体走 0600 临时文件 + `trap` 删除，`curl -d @file`，所以脚本里出现的只有 `"$pw"` 变量名；实在需要
非交互执行，就先把口令写进一个 0600 文件、由脚本 `read` 它，别放进命令行参数。
§6.2 那条（§8.2 所引）期望里还列了 authenticate / token revoke / 快照落盘 / run 查询——同走
`internalErr` 出口（按代码应一致），本次只实测了登录写路径。

### 9.5 未收口

- 生产控制器升级到带 `degradedReason` 的服务端（§8.3 第 4 项）——属发版后动作（升级即验证），
  不构成发版前置；待下一版（`[Unreleased]`，若定为 v0.1.4）发版后随升级完成。
- 0.1.3 上「为什么降级」只能翻审计：上面两轮演练在 `/readyz` 也只有 `degraded:true`，原因要靠
  `pve-ci audit --server <url>` 的 `reconcile_failed`（需 org 管理员、只回最近 200 行）。带
  `degradedReason` 的服务端上线后此条自动收口（见 `docs/operations.md` §1）。
- 12-27 那次本地 `ssh` 替身演练没有留档（未入库、无输出记录），因此**不作为验收证据**；同进程
  自愈的证据改用上面的 blackhole 演练与 `internal/worker/resilience_test.go` 单测。
