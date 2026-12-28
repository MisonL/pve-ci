# 运维手册

一期部署形态是一台 LXC 里的 `pve-ci server` 单进程（SQLite 状态库）+ 一台 PVE 宿主 + 一台 Windows
构建机。**安装、备份、升级、恢复演练的具体命令不在这里**——它们的唯一出处是
`deploy/lxc/install.md`（升级见其 §6，恢复见 §5 与 `deploy/lxc/restore-drill.sh`，安全边界见 §7）。
这份文档只回答 day-2 的四件事：看什么、多久看一次、出问题先动哪里、哪些风险是设计上接受的。

## 1 每天要看的东西

| 信号 | 怎么取 | 说明 |
| --- | --- | --- |
| 服务端是否健康 | `pve-ci info`（或 `systemctl start pve-ci-watch.service` 看它的 JSON） | `degraded:true` 表示 worker 的宿主对账/后端未收敛，worker 暂停认领新 run（提交的 run 会排队到 deadline 后 `queue_refused`）；同响应的 `degradedReason` 是那次收敛失败（脱敏后），旧版 server 没这个字段；完整事故线（`reconcile_failed`/`reconcile_recovered`）看 `pve-ci audit --server <url>`。清降级不需要人工重启：下一轮收敛成功即自动清（若控制器随宿主重启被带起来，新进程也会按审计里未关的事故补关，见下文） |
| 备份有没有在长 | `watch` 的 `backupAgeSeconds`，或 `ls /var/backups/pve-ci/sets/` | 备份进程失败会立刻走 `OnFailure`；**watch 抓的是另一种坏法**：进程"成功"但 sets 不再新增（盘满、timer 没装、保留期把历史清光了） |
| 队列有没有堆积 | `pve-ci capacity`、`pve-ci run list --project <p>` | 一期是串行 lane，排队是常态（见 §3） |
| 版本与契约 | `pve-ci info` 的 `version`/`contract` vs `pve-ci --version` | 见 §4 |
| 单元是否活着 | `systemctl is-active pve-ci.service`、`systemctl list-timers pve-ci-*.timer` | timer 没 active 等于没有备份也没有巡检 |

巡检单元：`deploy/lxc/pve-ci-watch.service` + `.timer`（每 5 分钟，起机后 2 分钟先跑一次）。
目标地址来自 `/etc/pve-ci/watch.env` 的 `PVE_CI_SERVER`/`PVE_CI_CACERT`，单元本身不含地址字面量——
它必须跟 `default.json` 里 server 的 `addr` 同址。`addr` 绑的是管理地址而这里留着回环时，服务完全正常
而巡检每 5 分钟报一次 `server_unreachable`（升级 v0.1.0 时真撞上，排查顺序：先 `curl --cacert … /readyz`
证明服务活着，再读 watch.env）。两项都没设时 `watch` 直接点名 `PVE_CI_SERVER`，不会猜回环、也不会退化成"去登录"。
findings 语义：`degraded` / `not_ready` / `server_unreachable` / `backup_missing` / `backup_stale`
是 fail（退出码 20，会触发 `OnFailure` 并按 `PVE_CI_ALERT_CMD` 投递）；`contract_mismatch` 只是 warn
（升级期两端不同代是正常状态，不该变成告警风暴）。投递按故障去重：持续异常默认每 6 小时重投一次
（`--repeat`），恢复后状态翻回 `ok`，下一次故障立刻再报——所以「好久没收到告警」不等于「一切正常」，
配一条 timer 本身的存活检查（`systemctl list-timers` 或看 `pve-ci-watch.service` 的最近退出码）。

`degraded:true` 时：有 `degradedReason` 就先看它（0.1.3 及更早的 server 没有这个字段），否则直接读
`pve-ci audit --server <url>` 里 `reconcile_failed` 的 `detailJson.error` 原文——该动词需要 org 管理员，
且只回最近 200 行，长时间降级后最早那条可能已被挤出窗口。若错误形如
`QmList: ssh qm-list failed: exit status 255 (stderr: Timeout, …)`，坏在宿主侧而不是控制器：先用
`install.md` §2.1 的连通性命令探宿主（
`ssh -i /var/lib/pve-ci/id_ed25519 -o UserKnownHostsFile=/etc/pve-ci/known_hosts -p 8164 pve-ci@<pve-host> qm-list </dev/null`
——行式动词必须关 stdin，否则 wrapper 会一直把 stdin 读下去；这串按 CT 内 root 写，0600 私钥只有 root 或 `pve-ci` 读得到，换账号要加 `sudo -u pve-ci`），再看 `:8006` 是否应答（TCP 能建连但 banner 超时、
`:8006` 无应答，通常是宿主用户态被拖住而不是断电）。能上控制台就查 `journalctl --list-boots`、
**宿主上的** `systemctl list-timers`（「上次激活」是否停在同一个时间点）、
`journalctl -b -1 -k | grep -i -e oom -e "Memory cgroup"`（看上一个 boot 需要 journald 持久化；
`-b -1` 只在中间没再重启时才指向你要看的那次，先用 `journalctl --list-boots` 认出 boot id 再用
`-b <boot-id>` 更稳。计数要带 `-q`：journalctl 没条目时会打一行 `-- No entries --`，`wc -l` 会把它数成 1，
且此时 journalctl 自身退出码仍是 0，别拿退出码当「有条目」）。
2026-12-26 的案例就是宿主上另一套负载的 cgroup 配置把宿主用户态饿死，见
`docs/process/2026-12-28-host-wedge-retro.md`。**读生产审计时注意**：`audit_log.id` 205–208
（2026-12-28 09:30Z–09:40Z 的两对 `reconcile_failed`/`reconcile_recovered`）是 `deploy/lxc/acceptance-phase1.md`
§9.1 那两次黑洞路由
演练留下的，`detailJson.error` 写的是 `Invalid argument`，不是宿主故障；真正的事故线只有 2026-12-26T00:31:45Z
的 `reconcile_failed` 与 2026-12-28T03:02:52Z 的 `reconcile_recovered`。宿主恢复后不需要人工重启控制器：同一进程下一轮收敛成功
就自动清降级；如果宿主重启把控制器 CT 一起带起来（`onboot: 1`），新进程也会按审计里未关的事故补关。
降级期间提交的 run 在 `queueDeadline` 内等到恢复就会被认领执行，等不到才按 `queue_refused` 结算。
两条延迟都实测过（12-28 在 CT110 内用 `ip route add blackhole <pve-host-ip>/32` 造故障、`ip route del`（IP 形式，`blackhole` 不接受主机名）
撤掉，进程未重启）：故障注入后 53 秒 `/readyz` 才出现 `degraded:true`，撤掉后 63 秒才回到
`degraded:false`——53/63 秒基本就是一个收敛 tick（`pve-ci server --reconcile-interval`，默认 1 分钟；
自己环境有没有改过用 `systemctl cat pve-ci.service` 看），因为黑洞路由让 `ssh` 在 `connect()` 就返回
EINVAL、不等 `ConnectTimeout=10`。
**但别拿这 53 秒当事故可见延迟的下限，也别用 ssh 旗标去推算它**：12-26 真实卡死从宿主停止写日志
（08:28:18 CST = 00:28:18Z）到审计落 `reconcile_failed`（08:31:45 CST = 00:31:45Z）实测是 **3 分 27 秒**。
**这个数不能用 ssh 旗标推算**：`ConnectTimeout=10` 按 OpenSSH 的 `ssh_config(5)` 手册页同时覆盖建连与
初始握手/密钥交换（这串旗标是 `internal/pvetransport/ssh.go:66-70` 用 `-o` 传的，部署里没有 ssh_config
文件参与生效），但 3 分 27 秒里 ssh 占多久**没测过**，别把旗标求和拿去和它比大小；`ServerAlive*` 要连上
并通过认证后才生效，这种形状到不了那一步。差额构成未逐段核——08:28:18 是宿主最后一条正常日志、不等于 ssh 开始失败的时刻，中间
还夹着 1 分钟一轮的节流；而且收敛这条调用链没有 per-call 截止（`internal/worker/reconcile.go:56-61` 直接用调用方
ctx，`internal/pvetransport/ssh.go:37-43` 的 `exec.CommandContext` 只跟 ctx；带超时的是启动镜像探针与
run 执行，不是这条）。所以既别拿演练的 53 秒当下限、也别把任何旗标和当上限，按实测留余量：认为「降级最坏几分钟
后才可见」，而不是 1 分钟内必见。也别把「刚恢复但探针还没翻」当成没恢复。要照这套办法自查，先读
`deploy/lxc/acceptance-phase1.md` §9.1 的四条前提（这是故意的故障注入）：期间不能有 run 在跑，也不能有
直连宿主的网络挂载；审计里会留下与真事故同形的 `reconcile_failed` 行（演练写 `Invalid argument`、宿主
真坏是 `Timeout`）且删不掉（`audit_log` 有 append-only 触发器）；若环境配了告警投递，`pve-ci watch`
每 5 分钟一跳，只有某一跳落在降级窗口内才投一条，同一次持续故障按 `--repeat`（默认 6 小时）去重，
窗口结束后下一跳读到 `ok` 就把去重状态翻回去、之后的新故障立刻再投（`cmd/pve-ci/watch_cmd.go:26,62`、
`:165-174`、`:201`）——代价不是「静音 6 小时」，而是审计里多两对同形行。收尾别只靠 `trap`：bash 5.2
实测在 TERM/HUP 下会跑 `trap … EXIT`，但被 `kill -9`、OOM 杀掉或容器重启时不会，所以路由要显式
`ip route del` 并核对 `ip route show | grep blackhole` 为空。
**看状态不要先靠登录**：`/healthz`、`/readyz` 在鉴权门之前返回（`internal/server/server.go:159-162`），
`pve-ci info` 走的就是 GET `/readyz`、不需要凭据，会话过期时照样能看到 `degraded:true`。12-26 那次
26 小时没发现，不是被 401 挡住，而是没人打这个探针（当天 19:02–19:24 的三条 `authenticate denied`
是匿名拒绝，同时那条 `list_clusters denied` 是已过鉴权后的 403 `org admin required`，见
`internal/server/handlers_runs.go:597`）——所以日常第一步就是 `pve-ci info` 或 `curl --cacert … /readyz`。

夜间回归单元：`deploy/lxc/pve-ci-nightly.service` + `.timer`（每天 02:30 **容器时区**——生产 CT 是 UTC，
即 10:30 CST；`RandomizedDelaySec=5min`，
`Persistent=true` 会补跑容器停机期间错过的那一趟）。它跑的是 `deploy/lxc/nightly.sh`——真实的一轮回归，
退出码即 verdict，失败走 `OnFailure=pve-ci-alert@pve-ci-nightly.service`。看结果：
`journalctl -u pve-ci-nightly.service -n 30`，或 `pve-ci run list --project <p>` 里那条
`nightly-<git sha>` 幂等键对应的 run（`--src` 不是 git 检出时退回 `nightly-<YYYYMMDD>`，见
`deploy/lxc/nightly.sh`）。**它进 journal 就够，别指望还有别的地方**：脚本本身不投递告警，
`OnFailure` → `pve-ci-alert@` 那个 oneshot 也只把失败的单元名与排查入口写进**本机** journal
（见 install.md §4.1），不出这台机器；能出去的是 `pve-ci watch` 自己的投递（`PVE_CI_ALERT_CMD` →
`alert-send`），而 watch 的 findings 里没有「nightly 没跑/失败」这一项——nightly 的可见面就是
journal 与 `pve-ci run list`。接外部通道优先用内置动词 `pve-ci alert-send`（**自 v0.1.3 起提供**；老版本的控制器上这个动词不存在，
配了也不会投递）：stdin 收 watch 的告警 JSON，
`--format wecom` 包成企微群机器人正文（`json` 则原文透传），目标只从 `--url-file` 指定的 0600 文件读——
**没有 `--url` 旗标是故意的**，带 key 的 URL 进 argv 就会被 `ps` 与 journal 记到。它还认通道 body 里的
`errcode`：HTTP 200 而 key 已失效时按失败退 20，不会让 watch 把去重时间翻过去、把这条故障静音。出站正文
再过一遍与本 CLI 出口同源的脱敏（`Redact`）：`server_unreachable` 的 detail 里带着控制器地址，
不脱敏就等于给内网地址开了第二条出机器的路；结论码与「哪一项坏了」保留。timer 没 enable 时夜间回归静默不发生，和没有备份是同一类"看着装了"的坑。

## 2 备份的判据

不是"备份任务退出码 0"就算数，要能回答"上周三那台构建机的现场还在不在"：

- 备份集是 `/var/backups/pve-ci/sets/<UTC时间戳>/`，`ci.db`（`sqlite3 .backup`）与 `state/` 同处一包；
  目录 0700、文件 0600。裸 DB 副本不够——它不含 TLS 私钥与 `reap-hmac.key`。
- 落点必须在独立卷/宿主文件系统，不要留在 CT 根卷里（做法见 install.md §5）。
- 加密备份的 age 收件人配在 `/etc/pve-ci/backup.env`；私钥**必须**放在容器之外，否则备份等于明文。
- 定期做恢复演练：`deploy/lxc/restore-drill.sh <备份集>`（它会做完整性校验、迁移校验、就绪探测，
  失败自动回滚并留 `pve-ci.failed-restore-*` 现场）。没演练过的备份按没有备份处理。
- 保留期由 `PVE_CI_BACKUP_RETAIN_DAYS`（默认 30）决定；调小之前先确认没有人需要更早的现场。

## 3 容量：串行 lane 的实测口径

一期 `maxParallel = 1`（设计文档 2026-12-16 的环境复核记录：一期单集群按 hello-win 实际
`maxParallel=1`，两个 agent 并发提交时合并/排队）：一个控制器同一时刻只跑一个 run，其余排队。
这不是"可能慢"，而是一条有明确上限的车道。下面数字来自生产控制器 `hello-win` 的 20 次真实 run
（`pve-ci run list --project hello-win --json`，2026-12-17 ~ 12-25），可直接当容量承诺引用：

| 情形 | 实测耗时 | 说明 |
| --- | --- | --- |
| 完整回归（真建 VM、真跑断言） | 183–215 s，中位约 194 s | 13/20 次落在这个带；这就是"一轮"的成本 |
| 命中结果缓存（同 tar + 同 config） | 8–30 s | 不建 VM、`destroyed:false`、verdict 带 `cachedFromRunId`；6/20 次 |
| 失败或 infra 重试路径 | 最长观测 765 s（另有 714 s、329 s） | 约 12–13 分钟；一次坏 run 占车道的时长是好 run 的 4 倍 |

由此得到的承诺与推论：

- **吞吐上限 ≈ 18 个真构建 run/小时**（3600/194），命中缓存时高得多。上限由"一轮回归的时长"决定，
  不是机器核数——加 CPU 不会让 lane 变宽，要么加控制器实例，要么等二期的调度器。
- **排队是真排队，不是并行**：2026-12-25 连提两份内容不同的源码（间隔 1 秒），前一条 queue 4.2 s /
  exec 182.2 s，后一条 **queue 192.6 s** / exec 180.7 s——第二条的等待时间约等于第一条的整轮时长，
  两条都 `passed`。也就是说 lane 上跑的是"串行 + 先来后到"，没有优先级与公平调度（见 §6.2）。
- **夜间回归算进容量**：`pve-ci-nightly.timer`（02:30 容器时区，生产 CT 为 UTC，见 install.md §4.2）本身就占一轮真构建，
  约 3 分钟、失败时 13 分钟。一期没有内置调度器，这个 timer 就是第一方那份外部驱动。
- **排队超时判 `queue_refused`（退出码 22）**。`--queue-deadline` / 配置里的 `queueDeadline` 控制上限
  （示例配置默认 30m），`0` 表示不设限——不设限时一次长故障会让整条队列干等，建议给一个明确值。
  按实测最差 13 分钟算，30 分钟的排队窗口能吸收两轮坏 run；把 nightly 与白天的提交挤在同一小时里时，
  先把 `queueDeadline` 调到能覆盖"nightly + 一轮坏 run"。
- 单个 run 的总预算是 `--run-deadline`（默认 2h）；`stop pve-ci.service` 会等当前 run 收尾
  （`--stop-grace`，默认 5 分钟），超时就以退出码 20 结束并触发告警——这是故意的，现场可能没收干净。
- 磁盘水位低于阈值时 infra 类失败并带 `capacity:*`，先清归档而不是重试。
- 想让第 N 个 agent 不等 3 分钟：先问它改的是不是同一份 tar + config。同提交重复提交会命中缓存，
  秒级返回；真正排队的是内容变了的那些。


## 4 版本与契约

- `pve-ci --version` 形如 `0.1.0 (contract 3, commit 1a2b3c4)`：contract 是 CLI/skill/服务端的兼容位，
  skill 的 `skill_contract_version` 与它同源（`pve-ci skill check` 会比对）。
  **skill 与 CLI 必须一起升**：旧 CLI 拿到新 skill 会打印
  `skill_contract_version drift: want "skill_contract_version: 2" (CLI contract 1)` 并以非零退出——
  这不是 skill 坏了，是这台机器的 CLI 该换了（反过来也一样）。装 skill 用软链，别在 harness 目录放副本。
- 服务端在 `/readyz` 与 `/healthz` 里回 `version` 与 `contract`。**旧版服务端没有这两个字段**：
  `info` / `watch` 不会因此判故障，但也确实拿不到版本，别把"没有 contract 字段"读成"契约不一致"。
- 升级顺序固定为：排空队列 → 快照/备份 → 换二进制 → `server migrate` → 启动 → `info` 核对。
  细节与回滚边界见 `deploy/lxc/install.md` §6；schema 一旦被 migrate 抬高，旧二进制会拒绝启动，
  回滚必须连状态一起恢复。

## 5 凭据

- 口令策略：至少 8 个字符（`internal/auth/auth.go`）；改口令会**原子吊销**该账号的全部会话与 PAT，
  agent 侧必须重发（`pve-ci passwd` 的 stderr 会提醒）。
- PAT 默认 90 天。清点：`pve-ci token list --project <p>`，全组织：`token list --all`。
  读输出要按字段判，别只看条数：**有 `revokedAt` 的是已吊销**（这个字段只在吊销时出现），
  没有的才是在用；在用里 **`lastUsed` 缺失 = 从未被使用过**，这种凭据（尤其是 admin 角色的）
  没有理由留着，直接 `token revoke`。数「有几枚在用」要把已吊销的行剔掉再数。
  发现疑似外泄就立刻 `token revoke`，再发新的——不要指望"短 TTL 会自己救你"。
- org 管理员只剩一个且口令丢了：停服务后用离线路径建号
  （`pve-ci user add --offline`，需 `--state-dir` / `PVE_CI_STATE_DIR` 指向控制器状态目录，服务必须停着，
  否则会被写锁拒绝）。这条路径会持有状态目录写锁，属于受控变更，做完记得重启服务。
- 审计条目只记 `actor`，不记 token id：多个 agent 共用一枚 PAT 时分不清是谁提的。按 agent 归因就
  一人/一 agent 一枚 PAT，并把 `token create` 输出的 id 记在台账里。
  注意 `token create` 只能给**调用者自己**铸令牌（服务端没有 `--user`，且要求调用方有
  `manage_tokens`）：管理员代铸的 PAT 一律记在管理员名下。要真按 agent 归因，给每个 agent 建账号并让它
  自己 `pve-ci login` 用会话提交，PAT 只作为"一个服务身份一枚"来发（实测见 `docs/usage.md` §2.3）。

## 6 残余风险（一期设计上接受、二期处理）

这些不是待修的 bug，是明确的边界，运维时要按"已知会坏"来对待：

1. **单控制器、单 SQLite**：控制器进程或 LXC 挂了就没有 CI，没有热备。缓解是备份 + 恢复演练，
   不是复制。
2. **串行 lane**：一个长 run 会拖住所有人的队列（见 §3），且一期没有优先级/公平调度。
3. **构建机网络**：示例拓扑里构建机走 `lan` 模式且自身防火墙关闭，靠宿主网桥隔离与网关 nftables
   做边界——网关或宿主配置被改动时，构建机是可达内网的。共享网络上的暴露面见 `SECURITY.md`
   与 `deploy/lxc/acceptance-phase1.md` §7。
4. **v1 账本轮转**：v1 的 JSONL 账本与 server 的 `ci.db` 是两套时点，`server migrate` 不搬 v1 历史；
   还在跑 v1 的机器要自己保留旧账本（见 `docs/v1-legacy.md`）。
5. **审计不可逆但也不回填**：`audit_log` 是 append-only，脱敏修复之前写入的旧行不会原地回填
   （旧行 `target` 可能仍是原始 IP）。清旧行只能走"备份→重建表"，属受控变更。
6. **告警链路自身没有告警**：`PVE_CI_ALERT_CMD` 投递失败只在当次巡检的 JSON/stderr 里留痕
   （`alertError`）。按 §1 的建议给 timer 存活本身留一条外部检查。
7. **无 Windows 客户端**：状态锁用 POSIX `flock`，Windows 上跑不了 CLI（见 README「安装」）。
   需要时先把 `internal/lock`、`internal/source`、`internal/pipeline` 的锁换成跨平台实现。
8. **溯源只到"谁建的"，不到"构建是密闭的"**：从 `v0.1.1` 起发布流水线为每份二进制签 SLSA build
   provenance（`actions/attest` + OIDC，见 `SECURITY.md`「构建溯源」），能挡住"整条 Release 连
   `SHA256SUMS` 一起被换成攻击者构建"这一类，因为附件的摘要必须对得上一条来自本仓库 `release.yml`
   的签名证明。挡不住的是 runner 本身被攻破，以及 `go build` 拉模块时网络/缓存的输入——
   一期不做密闭构建（hermetic build）与受信构建者（可复用 workflow）。对完整性有硬要求的使用方仍应
   自行从源码 `make dist` 比对字节；`v0.1.0` 及更早的产物没有 attestation，`gh attestation verify`
   对它们必然报"找不到证明"。
9. **`auth.Action` 里的 `reap` / `destroy` / `manage_clusters` 目前没有引用点**：这些门禁实际由
   "是否 org 管理员"的直接判断实现（`internal/server/handlers_admin.go`）。行为是对的，但读角色表
   会误以为它们按项目角色授予——改这块时先看 handler，别按常量表推断。
10. **PAT 只能自铸，不能代铸**：`token create` 按调用方 subject 建令牌，没有 `--user`；而它又要求
    调用方在该项目上有 `manage_tokens`，所以 runner 账号既拿不到别人的 PAT、也不能给自己发（实测
    403 `manage_tokens required`）。结果是"多 agent 各自归因"目前只能靠**每 agent 一个账号 + 会话**，
    或者接受管理员代铸 PAT 的 `actor` 全记在管理员名下。二期补 `token create --user <id>`
    （仅 org 管理员，令牌角色上限按**目标账号**的项目角色算，审计同时记 issuer 与 subject）。

