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
