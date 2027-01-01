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

# 备份/恢复演练（隔离 LXC）：备份集在 sets/<stamp>/，布局按有没有配 age 收件人分两种——
#   明文模式：ci.db + state/ + hmacFingerprint
#   加密模式：backup.tar.gz.age + hmacFingerprint（ci.db 与 state/ 在归档里；生产控制器是这种）
# 完整脚本见 deploy/lxc/install.md §5「恢复演练」：解密/完整性/migrate 校验全部在临时目录
# 通过后才 systemctl stop 并切换，失败自动回滚。
# 已废弃顺序：不要照抄旧流程的「先 systemctl stop 再校验」（会无谓中断线上服务）；
# 旧的顶层 /var/backups/pve-ci/ci-<stamp>.db 布局已移除，别再按它恢复。
# 下面只做只读体检，服务保持运行；停服务/切换/回滚由 install.md §5 的 restore-drill.sh 负责，
# 解密+integrity_check+migrate 那串校验也归它，别在这里重抄一份（两处各一份时跑掉的总是旧的那份）：
# 注意本块含 exit 1：整段粘进交互式 shell 时，失败分支会把 shell 一起退出（旧块同样如此）；
# 要避免就整段交给 bash -c '…' 跑。
SET=/var/backups/pve-ci/sets/<stamp>
# 集本体必须存在：明文集看 ci.db + state/，加密集看 backup.tar.gz.age。
# 只有 hmacFingerprint 的残集（比如人工清大文件腾空间）在这里就要拦下，别等到恢复时才发现。
[ -s "$SET/hmacFingerprint" ] || { echo "incomplete set: missing hmacFingerprint" >&2; exit 1; }
if [ -s "$SET/ci.db" ]; then                    # 明文模式：就地跑完整性校验
  [ -s "$SET/state/reap-hmac.key" ] || { echo "incomplete set: missing state/reap-hmac.key" >&2; exit 1; }
  sqlite3 "$SET/ci.db" 'PRAGMA integrity_check;' | grep -qx ok \
    || { echo "integrity_check failed" >&2; exit 1; }
elif [ -s "$SET/backup.tar.gz.age" ]; then      # 加密模式（生产控制器）：解密+迁移校验归 restore-drill.sh
  :
else
  echo "incomplete set: neither ci.db (plaintext) nor backup.tar.gz.age (encrypted)" >&2
  exit 1
fi
# 两种模式共用的下限：集里记录的 HMAC key 指纹是否等于线上那把
# （不等 = 这份集不是当前状态目录的配套备份，恢复出来 reap 标记会全废）。
if [ "$(cat "$SET/hmacFingerprint")" = "$(sha256sum /var/lib/pve-ci/reap-hmac.key | cut -d' ' -f1)" ]; then
  echo "fingerprint matches live key"
else
  echo "fingerprint MISMATCH: set record vs live /var/lib/pve-ci/reap-hmac.key" >&2
  exit 1
fi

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
| 串行 lane（一期 `maxParallel=1`） | 一个长 run 拖住整条队列；有优先级与先来先服务（见 §11 与 `docs/usage.md`），但**没有按项目的公平份额与配额**，任何 `submit_run` 角色都能提交 `--priority 10` 把别人推后 | 外部 cron/CI 控制提交节奏；`--queue-deadline` 给排队上限；`capacity`/`run get` 的队列读数与 `watch --queue-max-wait` 让积压可见 | 出现"排队时间影响交付"的实际投诉（生产已有 3 例 `queue_refused`，见 §11；公平份额与配额本身排二期） |
| 一期没有内置调度器 | 夜间回归靠外部触发，触发链不在本仓库保证范围内 | `deploy/scheduler/` 的 v1 链路可复用；文档明确写"由外部调度" | 需要内置调度/优先级时（二期） |
| 构建机走 `lan` 模式且自身防火墙关闭 | 共享开发机在局域网内可被 SSH/RDP；构建 key 与每轮独立目录只降低互相污染 | 测试 VM 单独隔离网段（`vmbr-ci`/`198.51.100.0/24`，默认无出站）；每轮 `net-gateway` + `egress-blocked` 断言实测 | 构建机换到非受控网络，或需要多租户构建 |
| 网关/宿主规则被改动即失去隔离 | 隔离依赖宿主 nftables 与网关转发配置，不是构建机能自证的 | 每轮 run 的 `egress-blocked` 断言；网络资产入仓库（`deploy/network/`）由 `TestNetworkAssetsContract` 固定 | 有人绕过仓库改宿主配置 |
| TLS 自签、无吊销通道 | 证书默认 825 天，没有 CRL/OCSP；泄露只能靠重签 | CA 只落控制器；客户端凭 `--cacert`/`PVE_CI_CACERT` 显式信任 | 需要接入企业 CA 或跨站点互信时 |
| 告警链路自身没有监控 | `pve-ci-watch.timer` 没跑或投递通道坏掉时不会有人知道 | 巡检结果以非零退出码进 journal；`PVE_CI_ALERT_CMD` 的投递失败写进当次 JSON 的 `alertError` | 接入值班系统后，给 timer 存活加外部检查 |
| 审计与归档的脱敏只在写入口径 | `audit_log` 是 append-only，修复前写入的旧行不回填（旧 `target` 可能是原始 IP） | 新写入统一脱敏；清旧行走"备份→重建表"的受控变更 | 需要对外提供审计导出时 |
| v1 账本与 `ci.db` 是两套时点 | `server migrate` 不导入 v1 JSONL 历史；备份仍带 `ledger.jsonl` | 存量 v1 机器自留旧账本；README 附录说明 v1 已退休 | 有人要求"一条时间线看历史结论"时 |
| 无 Windows 客户端 | 状态锁用 POSIX `flock`，Windows 构建直接失败 | 发布产物明确只出 macOS/Linux；文档写明不支持 | 出现真实的 Windows 控制机需求 |
| 破坏性管理动作的确认门只在 CLI 层 | `project delete` 需 `--yes --confirm <逐字重复的项目号>`、`reap`/`vm destroy` 需 `--execute --yes` + 调度器角色门；但拿 org 管理员 PAT 直接打 `DELETE /v1/projects/{id}` 不经过这些门 | 门在构造客户端之前拦（有测试）；服务端只认 org admin，且项目有活跃 run/VMID 占用时 409；`audit_log` 不被级联删除，删除动作本身可追 | 二期在服务端加确认字段/审批流（spec §19「权限与审计」），届时必须抬契约号 |
| 恢复没在「当前脚本 + 生产集」组合上演练过 | 加固后的 `restore-drill.sh` 与加密集只在 12-27 的隔离容器验过（集是容器自产的）；12-17 的真机演练是加固前流程与明文布局 | 每日集结构/权限/HMAC key 指纹已在 12-31 对生产集核对（§10）；私钥只在恢复侧，控制器无 | 维护者带私钥对一份生产集跑通一次完整演练之前，备份按「未演练」对待（`docs/operations.md` §2 口径） |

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
| §7 对账 | `token revoke --project --id` 后该 PAT 打 `run list` → `unauthenticated (HTTP 401)` → exit 30；`audit --server` 有 `login`（target `[REDACTED-IP]`）、`reconcile_failed`、`submit_run`、`token_created`，整份 JSON 无裸 IP；`UPDATE`/`DELETE audit_log` 被 `audit_log is append-only` 拒 |
| §8 | 卸载命令生效：单元删净、`daemon-reload` 干净；`/var/lib/pve-ci`、`/etc/pve-ci`、`/var/backups/pve-ci` 按文档保留。**一处 runbook 缺陷**：没按 §9 装 `pve-ci-route.service` 时，`systemctl disable --now … pve-ci-route.service` 整条命令 exit 5（`Unit pve-ci-route.service not loaded`），其余单元其实已停已禁用——本 PR 已修（route 拆成独立行并按存在性判断，见 `install.md` §8） |

### 8.2 §6.2 末尾「复评新增/改判的契约码」逐行补证

| 场景 | 期望 | 本轮实测（真实 HTTP，非单测） |
|---|---|---|
| 快照上传 Content-Type 不是 `application/x-tar` | 415 `unsupported_media_type` | **成立**：`POST /v1/source-snapshots`（cookie+CSRF+`X-Project`）带 `application/octet-stream` → 415；换 `application/x-tar` → 201 |
| 快照 tar 结构超限 | 400 `archive_too_large` | **成立**：20001 条目（20 000 上限）的 tar → HTTP 400，CLI exit 30 |
| 提交引用别的项目的 tarSHA | 403 `forbidden` | **成立**：项目 p2 的独立快照 tarSha 拿到 hello-win 提交 → `forbidden: snapshot belongs to another actor (HTTP 403)`，CLI exit 30 |
| 同 IP 连续撞口令超登录速率窗口 | 429 + `Retry-After` | **成立**：并发 16 次 → 13 次 429 `rate_limited`（`Retry-After` 1–3s）；账号锁定 423 + `Retry-After` 300 也实测：同一 (用户名,IP) 连错 5 次后，对的口令同样 423 |
| 认证/存储查询期间 DB 故障 | 500 | **未覆盖**：本轮没能在不改代码的前提下稳定制造查询期 DB 故障——用管道把 `BEGIN EXCLUSIVE` 持住 12s 期间发起登录，等了约 9s 仍回 200，没能确认锁真的覆盖了那次写事务（原因未查）。按代码应能复现：DSN 是 `busy_timeout(5000)` + `_txlock=immediate`（`internal/store/store.go:185`），登录写失败经 `internalErr` 回 500（`internal/server/server.go:651-655`）——下次在交互式 sqlite3 会话里把事务持有跨过整个登录请求 |

附带：cookie 无 `X-CSRF-Token` 的写请求 → 403 `csrf_required`（§6.2 已有行，复测通过）。

### 8.3 仍未验（要生产宿主恢复）

真 Windows VM 全程（clone / QGA / guest 断言 / 销毁）、`vmbr-ci` 与网关 CT 的网络行为、
宿主侧 `pve-ci-host` 强制命令 wrapper 的受限面、生产控制器升级到带 `degradedReason` 的服务端、
生产上降级→自动恢复的一次真实观测。**这些没验完不发版。**

最后一项之外，「生产控制器升级到带 `degradedReason` 的服务端」也只能由一次发版关闭：
`degradedReason` 是 `main` 上的服务端改动，最新发布版 v0.1.3 的 `/readyz` 里没有该字段。

---

## 10. 2026-12-31 生产备份集可恢复性核对（只读，未停服务）

对象：CT110 上最新的真实生产备份集 `sets/20261230T033030Z`（不是 §8 容器里自产的那份）。
命令全部只读，未 `systemctl stop`、未切换 `/var/lib/pve-ci`、未改任何单元或配置。

| 项 | 结果 |
|---|---|
| 集内布局与权限 | `backup.tar.gz.age` + `hmacFingerprint`，目录 0700、两文件 0600，属主 `pve-ci:pve-ci` —— 与 `install.md` §5 的加密模式描述一致 |
| 容器格式 | 头 16 字节为 `age-encryption.org`，是合法的 age 容器 |
| key 指纹对账 | 集内 `hmacFingerprint` == `sha256sum /var/lib/pve-ci/reap-hmac.key` 的哈希段 → **相等**。即这份集记录的 HMAC key 就是线上当前那把，恢复后 reap 标记不会全废 |
| 保留与调度 | `sets/` 共 8 份（每日一份，保留窗口生效）；`pve-ci-backup.timer` `LastTriggerUSec=2026-12-30 03:30:30Z`、`NextElapseUSecRealtime=2026-12-31 03:30:00Z`，`pve-ci-backup.service` 的 `ExecStart` 指向 `/usr/local/lib/pve-ci/backup.sh` |
| §4 体检块 | 新块在 CT110 上实测了加密集侧四个互异分支端：真加密集（有归档+指纹匹配）→ `fingerprint matches live key`、rc=0；只有 `hmacFingerprint`（无 ci.db 无归档）→ `incomplete set: neither ci.db … nor backup.tar.gz.age`、rc=1；有归档但缺 `hmacFingerprint` → `incomplete set: missing hmacFingerprint`、rc=1；有归档但指纹错 → `fingerprint MISMATCH`、rc=1。改前旧块对真加密集复现失败（rc=1）。**明文 if 分支没有生产实跑**——生产的 8 份集全为加密集——它的正确性由逐行推演、`bash -n`、以及与 `restore-drill.sh:72` 同形的 `integrity_check | grep -qx ok` 门（`:108` 是迁移后的同形门）共同覆盖；改前旧块的缺陷（断言 `$SET/ci.db`，加密集必走 `incomplete set`）是本轮实测复现的 |

### 10.1 仍未验（这一项关闭前，备份按「未演练」对待）

**没有一次「用恢复侧 age 私钥、拿生产集、跑加固后的 `restore-drill.sh`」的完整演练。** 现有的两次记录都差一截：

- 2026-12-17 那次（§6.6）是**加固前**的流程、明文布局，且文档自己标注「先停服务再校验」的顺序已废弃；
- 2026-12-27 那次（§8 的 §5 行）跑的是加固后的脚本与加密集，但集合是**那个隔离容器自己产出的**，不是生产集。

私钥按 `install.md` §5 只放在恢复侧——本轮核对确认 CT110 上 `/root/keys` 不存在（控制器只持有收件人）。
所以这一步要维护者带私钥做，命令如下（脚本正文以 `restore-drill.sh` 为唯一出处，勿把脚本内容粘进
交互式 root shell——脚本头部的告诫；判据见 §8 的 §5 行）：

```sh
# 在隔离 LXC 里，把生产的一份集取过去（rsync 整目录，保持 0700/0600），然后：
sudo AGE_KEY=/root/keys/pve-ci-backup.age bash /usr/local/lib/pve-ci/restore-drill.sh /var/backups/pve-ci/sets/<stamp>
```

判据见 §8 的 §5 行：退 0、打印 `hmacFingerprint matches backup set record`、服务自动复位、
`/readyz` 正常、旧现场留在 `/var/lib/pve-ci.pre-restore-*`。按 `docs/operations.md` §2 的口径
「没演练过的备份按没有备份处理」，在这条补齐之前，本节只证明备份**产出**健康，不证明**恢复**可用。

---

## 11. 生产排队与长尾取数（`hello-win`，2027-01-01 复核）

`docs/operations.md` §3 的容量数字出自这里，命令与口径留痕（全部只读，`sqlite3 -readonly`
以 `pve-ci` 身份跑，不改状态目录、不停服务）：

```sh
# 在 CT110 上（宿主侧 `pct exec 110 -- …` 进入；注意它不读 profile，PATH 里没有
# /usr/local/bin——跑 sqlite3 无妨，跑 pve-ci 要写全路径或改用 `pct exec 110 -- sh -lc '…'`，
# 否则报 lxc_attach_run_command: No such file or directory）
# 0) 前置：必须没有正在跑的 run，否则下面的样本会漏掉它（本节上一版就是这么差了一条）
sudo -u pve-ci sqlite3 -readonly /var/lib/pve-ci/ci.db \
  "select count(*) from runs where state not in ('done');"      # 期望 0
# 1) 总量与分布（注意：这里没有 failureClass 的行不等于「验证通过」，见下方口径）
sudo -u pve-ci sqlite3 -readonly /var/lib/pve-ci/ci.db \
  "select coalesce(json_extract(verdict_json,'$.failureClass'),'NONE'), count(*)
     from runs group by 1 order by 2 desc;"
# 2) 执行时长样本（分钟），排序后自己取秩
sudo -u pve-ci sqlite3 -readonly /var/lib/pve-ci/ci.db \
  "select (finished_at-started_at)/60000000000.0 from runs
     where state='done' and started_at>0 and finished_at>started_at order by 1;"
# 3) 长尾与拒绝（阈值单位是分钟，与第 2 条同一列；>30 即超过 30 分钟）
sudo -u pve-ci sqlite3 -readonly /var/lib/pve-ci/ci.db \
  "select datetime(created_at/1000000000,'unixepoch'), substr(id,1,22),
          coalesce(json_extract(verdict_json,'$.failureClass'),'NONE')
     from runs where (finished_at>started_at and started_at>0
            and (finished_at-started_at)/60000000000.0>30)
        or json_extract(verdict_json,'$.failureClass')='queue_refused' order by created_at;"
```

读到的事实（2027-01-01 全量复核，前置检查为 0 条非终态）：54 条 run 全部到达终态；
50 条有执行时长，**最近秩**口径下 p50 2.7 分钟、p90 3.5 分钟、p95 11.8 分钟；
最长的三条是 **125.9 / 12.7 / 11.8 分钟**——125.9 那条是 12-17 演练中被 abort 的（唯一超过 30 分钟者），
**排除它之后的最差一轮是 12.7 分钟**（不是 p95 的 11.8，两者是不同统计量，引用时别互换）；
`queue_refused` 共 3 条
（12-17 演练 1 条，12-26 与 12-27 事件窗口各 1 条）。failureClass 分布：NONE 24、
infra_failed 8、build_failed 5、aborted 4、test_timeout 3、queue_refused 3、
build_infra_failed 3、config_invalid 2、cancelled 1、test_failed 1（合计 54）。

口径说明（别把这些数字当结论用错）：

- **NONE 不等于「验证通过」**：它是「verdict 里没写 failureClass」的行。54 条里有 4 条
  `started_at=0`（3 条 `queue_refused` 加一条 12-17 的重放行 `20261217T065208-hellowin-e78a`，
  其 verdict `force=true`、`action` 为空、`runId` 指向另一条 run），所以时长样本是 50 而不是 54；
  要「真正的 pass」得另按 verdict 结论字段核，不能拿 24 当量。
- **百分位必须把 n 和算法一起写**：此处用最近秩（第 `ceil(p·n)` 个，1-based）。同一批 50 条
  换成线性插值是 p90 3.67；把 12-31 那条夜间 run 摘掉（该样本时长 3.54 分钟，n=49）则是最近秩 4.84 / 线性 3.80——
  四个数都来自同一份时长列，只是 n 与取法不同。本节上一版的毛病正是只给了数没给口径：
  它记的 p50/p90（2.7/3.5）与「50 条 + 最近秩」完全吻合，说明当时读到的就是 50 条样本，
  而样本数被抄成 49、run 总数被抄成 53——两个计数各少一条，读者无从判断哪个数不可信。
- 分母是**这台控制器上跑过的全部 run**，含验收演练与负向矩阵，不是纯夜间回归；
  p50/p90 因此偏「真实回归」，长尾那条来自演练而不是常规负载。
- `created_at`/`started_at`/`finished_at` 存的是纳秒，换算 Unix 秒要除以 1e9、
  换算分钟要除以 6e10（本节第 2、3 条同一列，别把 30 分钟写成 1800）；
  容器时区是 UTC，`datetime(...)` 出来就是 UTC。
- 排队时长与 `queue_refused` 的判据来自 `verdict_json`，不是 `flags_json`。
- 上面几条对 `verdict_json` 用 `json_extract`：若库里有一行是非 NULL 的非法 JSON，
  整条查询会以 `malformed JSON` 失败（rc=1）而不是跳过那行。真撞到就按数据异常排查，
  别把它读成「没有数据」。
- 这一节只证明「长尾存在且能被发现」；把队列读数变成运维可见的动作在
  `docs/operations.md` §3 与 §5，公平份额与配额本身仍是二期。

## 12. 新 CLI 打旧服务端：兼容性实测（2027-01-01，本地真 0.1.3 二进制）

`docs/usage.md` 与 CHANGELOG 里「新 CLI 打在没升级的服务端上会显式失败、不会静默给错数据」
此前只有单测支撑。本轮用**真正的 v0.1.3 二进制**（commit `a638773`，本地构建）起一个服务端，
把三条路径各跑一遍。环境是本机临时 HOME 沙箱，**不是生产控制器**：结论只说明「旧服务端会怎么答」，
不涉及生产数据，也不构成对生产的一次验收。

搭建（用完即删，全程不碰真机状态目录）：

1. `git worktree add --detach <dir> v0.1.3`，`go build -o <tmp>/pve-ci-013 ./cmd/pve-ci`。
2. 配置直接取 `deploy/lxc/config.example.json`，把 `mirrorRoot`/`identityFile`/`knownHosts`/
   `build.windowsCI.*` 指向临时目录、`addr` 指 127.0.0.1、TLS 留空走明文 HTTP。
   0.1.3 的 server 模式必需 `mirrorRoot` 与 `build.windowsCI`（`cmd/pve-ci/server_cmd.go:69-72`、`:123`）。
   **别照内层 `Config` 结构判断「配置读不进来」**：`queueDeadline`/`build` 在 `Config` 上是
   `json:"-"`，但 JSON 实际走的是 `jsonConfig` DTO（`internal/config/config.go:141-157` 显式声明
   `queueDeadline` 与 `build.windowsCI`），照 example 补全就能起来。
3. `pve-ci-013 server migrate` → `schema=6`。若先前有一次失败启动留下 `ci.db`，migrate 会**拒绝**
   铸造新的 HMAC key（fail-closed，与 §10 的口径一致），清空 state 目录重来即可。
4. `user add --offline` 必须在服务端**停着**时跑（运行中的 server 持写锁，会报
   `lease held by pid …`）。起来后用本分支 CLI `login --server http://127.0.0.1:<port> --name <u>`。

实测（客户端 = 待发布版本）：

| 命令 | 旧服务端的答复 | 客户端退出码与行为 |
| --- | --- | --- |
| `watch --queue-max-wait 1m` | `capacity` 200，但响应里**没有 `queue` 段** | 20；发现项 `queue_check_failed`，detail 明写「服务端版本可能过旧」，`queueChecked:false`——不冒充健康 |
| `run submit --priority 5` | 400 `bad_request: invalid JSON body`（未知字段规则触发） | 30；**旧报文不点名是哪个字段**，用户看不出是 `priority` |
| `project delete --id p1 --dry-run` | 404 `page not found` | 30；只发出一次预览读，**没有发 DELETE** |

「没有发 DELETE」不是从服务端日志推的——0.1.3 的 server 不打请求日志，空日志等于没有证据。
改用一个记录请求方法的本地一次性 HTTP 端点抓实际报文：`--dry-run` 一轮只收到
`GET /v1/projects/p1/impact`；补上 `--yes --confirm p1` 才收到 `DELETE /v1/projects/p1`。
顺带记一条会话隔离行为：saved session 属于另一 origin 时，CLI 先警告
`not sending its credentials.`（原文如此：复数、带句号）再匿名发请求，不会把凭据带到别的地址去。

边界：本节验的是「旧服务端 + 新客户端」的失败形态。生产 0.1.3 上**没有**跑这些命令——
`run submit`/`project delete` 会写状态，属生产变更，需另行授权。
