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
tar -C . -cf /tmp/src.tar examples/hello-win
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

## 4. 运维项

```sh
# 日志轮转：撑大后重启，启动即轮转
scripts/acceptance/gen-log.sh /var/lib/pve-ci 60
systemctl restart pve-ci.service
ls /var/lib/pve-ci/logs/            # 期望 server-*.log.gz，且留存份数 ≤5

# 备份/恢复演练（隔离 LXC）
systemctl stop pve-ci.service
cp /var/backups/pve-ci/ci-<stamp>.db /var/lib/pve-ci/ci.db
sqlite3 /var/lib/pve-ci/ci.db 'PRAGMA integrity_check;'     # ok
pve-ci server migrate --state-dir /var/lib/pve-ci           # 对比 hmacFingerprint
systemctl start pve-ci.service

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

### 6.3 修复：接管路径的 ISO 清理与 cleanup 证据

首次 candidate 崩溃重演（`20261217T050536-hellowin-e1a5`）暴露两点：

1. `Reconcile.adoptOrAbort` 只销毁 VM，不删该 run 的 ISO —— 事件流缺 `iso_delete_issued`/`iso_deleted`（spec §1345 要求进程内 reconcile 收敛 ISO 残留）。
2. 接管后的 verdict `cleanup={destroyed:false,isoDeleted:false}` —— `classVerdict` 只填 status/failureClass/errorKind。

修复（commit `f19aa41`）：`adoptOrAbort` 与 `reapListed` 在证实销毁后追加 `deleteRunISO`（`iso_delete_issued` → 删除 → `GONE` → `iso_deleted`）；`lostVerdict` 写实 cleanup；`reconcile` 增加 `sweepOrphanISOs` 按 runID 回收终态且不在保留期的 ISO（未知 runID、活跃、保留一律不动）。TDD 新增 4 个 worker 测试 + 1 个 pipeline 测试（RED→GREEN）。

修复后重演（`20261217T062304-hellowin-a15a`）：`done/aborted`、`cleanup={destroyed:true,isoDeleted:true}`、事件含 `iso_delete_issued`→`iso_deleted`；首轮卡住的 `20261217T044354-hellowin-27dd` 也自然收敛为同样结果。

### 6.4 运维项演练（2026-12-17，控制器 LXC 110）

**日志轮转**：`gen-log.sh /var/lib/pve-ci 60` 写出 61MiB → `systemctl restart pve-ci.service`：
`logs/server-20261217T071612.log.gz`（230558 字节，0600）+ 新的 0 字节 `server.log`；留存份数 ≤5。

**备份/恢复**（隔离到 `/tmp/pve-ci-restore` 验证，未覆盖线上）：
- `backup.sh /var/lib/pve-ci /var/backups/pve-ci` → `ci-20261217T071935Z.db`（303104 字节，0600）+ `state/`（0700）。
- 恢复后 `sqlite3 ... "PRAGMA integrity_check;"` → `ok`；`server migrate` → `schema=1 hmacFingerprint=5a1606b4…`（与线上当年指纹一致）；
- 历史可读：`select count(*), max(created_at) from runs` → `23|1797490542536842650`；API `GET /v1/runs?project=hello-win` 200、23 条。

**升级/回滚**：
- 回滚到上一提交二进制（bde4ee8）：`server migrate` → 同指纹，`readyz=200`，历史 23 条可读；
- 升级回新二进制（f19aa41，sha 29568d11…）：`server migrate` → 同指纹，`readyz=200`。

演练后已清理 `/tmp/pve-ci-restore`、临时二进制、`/usr/local/lib/pve-ci/pve-ci.prev`，无遗留 drop-in。

### 6.5 已删除的临时对象

- 临时项目 `p2`（用于跨项目/取消他人 run 测试）及其 runner token 已删除。
- 所有注入用 systemd drop-in `/etc/systemd/system/pve-ci.service.d/accept.conf` 已移除，服务器已恢复默认配置并重启（`readyz=200`）。
