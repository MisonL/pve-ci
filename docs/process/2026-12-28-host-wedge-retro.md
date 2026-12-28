# 2026-12-26 宿主卡死事件复盘

- **事件**：生产 PVE 宿主自 2026-12-26 08:28（CST）起，宿主侧用户态（journald、sshd、pveproxy、
  systemd timer）失去响应，到 2026-12-28 11:01（CST）人工重启才恢复——宿主失联约 50 小时 33 分。
- **影响**：生产控制器 2026-12-26 00:31:45Z 起 `degraded` 并暂停认领，2026-12-28 03:02:52Z 补关
  （降级 50 小时 31 分）；12-26、12-27 两次 nightly 在 30 分钟 `queueDeadline` 后按 `queue_refused`
  结算；12-28 的 nightly 排队 28 分钟后赶上恢复，被认领并 `passed`（真 Windows VM 全程）。
- **根因**：宿主上另一套负载（`hostsrv.slice` / `docker.service`）的一个 transient 检查单元
  `hostsrv-slice-check.service` 的内存上限是 0，内核在其 cgroup 里陷入无限 memcg-OOM 循环，
  printk 风暴把宿主用户态饿死。**不是 pve-ci 的缺陷。**
- 本篇收拢时间线、根因证据，以及这次事件（连同 12-27 无宿主验证、12-28 恢复）暴露的 pve-ci 侧
  改进项；验收补证在 `deploy/lxc/acceptance-phase1.md` §9。命名口径：`hostsrv.slice` /
  `hostsrv-slice-check.service` 是宿主上的**实际单元名**（没有匿名化，便于到宿主上逐条对照；若需
  对外完全匿名，可整体替换成 `<build-slice>` 一类占位），肇事账号写作「构建负载的服务账户」，
  宿主存储挂载点用 `<pve-data-mount>` 占位、来源工作站用 `192.0.2.200` 占位（`192.0.2.0/24` 是
  RFC 5737 的文档地址段，与 `deploy/lxc/install.md` 同口径）。控制器 CT 在本组文档里写的是实机编号
  （`CT110` / `pct config 110`），与 `install.md` 用 `<ctid>` 的通用写法不同——那是部署手册的占位、
  这里是本机事件记录，两者不要混抄。

## 时间线（CST = UTC+8；行内以 `Z` 结尾的是 UTC，取自行内引用的日志字段）

| 时间 | 事件 |
| --- | --- |
| 12-26 08:21 | 宿主上出现 `/etc/systemd/system/docker.service.d/hostsrv.conf`（`Slice=hostsrv.slice`） |
| 12-26 08:26–08:28 | 写入 `/etc/systemd/system/hostsrv.slice`（`CPUQuota=400%`、`MemoryMax=10G`、`IOWeight=50`、`TasksMax=4096`）；`<pve-data-mount>/hostsrv/` 下落工具链；构建负载服务账户的 `.bashrc`/`.profile` 只追加了 Go 工具链的环境变量 |
| 12-26 08:27–08:28 | 该服务账户（有 sudo 权限）两次从管理网一台工作站（192.0.2.200 占位）登录，执行过 `sudo id -un` |
| 12-26 08:28:18 | 宿主 journald 最后一条正常日志；此后 2 天多没有新的正常日志，直到重启前最后 102 秒（10:59:44 → 11:01:26）倒出下面那批 OOM 转储。顺序是：slice 与 drop-in 先落盘（08:21 / 08:26–08:28），transient 自检单元在这之后开跑并撞上 `memory.max=0`，从最后一条正常日志到卡死不到一分钟——自检单元自身的首条记录时间拿不到（正好落在 journal 断流里），只能这样夹出来 |
| 12-26 08:31:45 | 控制器第一次 `reconcile_failed`（`QmList: ssh qm-list failed: exit status 255 (stderr: Timeout, …)`），`degraded:true` |
| 12-26 09:13:12 / 09:15:51 | 宿主控制台两次 `root pts/0` 会话，都没有正常登出（`last` 记 `crash`，直到 12-28 重启才闭合）；是谁登录、当时看到什么，未查明 |
| 12-26 10:34:54 | nightly 提交 `20261226T023454-hellowin-164b29c1`；11:05:30 结算 `failed/queue_refused` |
| 12-26 19:02–19:24 | 工作站上有 CLI 会话被拒（`authenticate denied` ×3 与一条 `list_clusters denied`）。这两类不是一件事：前者是匿名/凭据不可用的拒绝，后者由 `internal/server/handlers_runs.go:597` 在**已过鉴权**后写（`org admin required`，403）。与降级是否可见无关——`/healthz`、`/readyz` 在鉴权门之前返回（`internal/server/server.go:159-162`），`pve-ci info` 就是 GET `/readyz`、不需要凭据，当时打一次就能看到 `degraded:true`；没看到的原因是没人打它 |
| 12-27 10:31:18 | nightly 提交 `20261227T023118-hellowin-a7edba2a`；11:01:27 结算 `failed/queue_refused` |
| 12-27 10:51–10:57 | 在一次「发布前还差什么」的检查里发现控制器已降级约一天（重新 `login` 后读到 `degraded:true`）；当天做无宿主验证（`acceptance-phase1.md` §8），修 `logout --offline`（PR #6）与 `install.md` 两处（PR #7） |
| 12-28 10:34:18 | nightly 提交 `20261228T023418-hellowin-7462b91d`，排队 |
| 12-28 11:01:49 / 11:01:52 | 人工重启宿主。**这两个数都是开机侧读数**：`last -F` 的 `reboot` 条目由新 boot 自己写（11:01:49）、新 boot 的第一条 journal 是 11:01:52；按下 `reboot` 的实际时刻没有被记下来（宿主用户态已停摆，shell 也回不去），是优雅重启还是强制重启同样未核 |
| 12-28 11:02:48–49 | 控制器 CT（`onboot: 1`，随宿主起来）启动；`pve-ci.service` 冷启动（`ExecMainStartTimestamp` 03:02:49Z、`NRestarts=0`） |
| 12-28 11:02:50–52 | 启动期的 mirror 探针写 `mirror_probe ok`（03:02:50Z）；新进程首轮收敛成功，按审计里未关的事故补 `reconcile_recovered`（03:02:52Z，`internal/worker/worker.go:851-855` 的「重启后补关」分支） |
| 12-28 11:02:52 | 排队中的 run 被认领（`startedAt` 03:02:52Z）；11:06:11 结束 `passed` |
| 12-28 17:30–17:40 | 在 CT110 内用 blackhole 路由做两轮「降级→同进程自动恢复」演练（进程未重启），补上 `acceptance-phase1.md` §8.3 第 5 项的另一半，见 `acceptance-phase1.md` §9.1 |

## 根因（宿主侧）

1. 宿主上新建了 `hostsrv.slice`，并把 `docker.service` 挂进去（`Slice=hostsrv.slice`）。磁盘上找不到
   任何 `hostsrv-slice-check.service` 的 unit 文件，也没有 timer/cron 提到它——判断是
   `systemd-run` 之类的 transient 单元，随重启消失。
2. 重启前最后一段 journald 倒出 **8,906,979 行**内核消息（口径见「证据索引」：一律 `-k -q`；18:30 与
   19:50 两次同数，当天更早首次实测得 8,050,221、那次时刻未记，856,758 行的差额原因未核），倒出的
   区间是 10:59:44 → 11:01:26（约 102 秒），反复是同一组：
   `systemd invoked oom-killer: gfp_mask=0xcc0(GFP_KERNEL), order=0, oom_score_adj=0` →
   `Memory cgroup stats for /hostsrv.slice/hostsrv-slice-check.service` →
   `memory: usage 0kB, limit 0kB, failcnt 16585634466` → `Out of memory and no killable processes...`。
   该 cgroup 的 `memory.max` 是 **0**、usage 也是 0：任何一次 page charge 必失败，而 cgroup 里没有可杀
   进程，分配方（systemd）原地重试。`failcnt` 到重启时约 166 亿（10:59:44 的 16585634466 涨到
   11:01:26 的 16595018586，即约 9.2 万次/秒）——说明循环从 08:28 起一直在跑，journal 是被憋到重启前
   才倾倒出来的；这条不只是推断：同一个 boot 上 `--since "2026-12-28 00:00:00" --until "2026-12-28 10:00:00"`
   与 `--since "2026-12-28 10:00:00" --until "2026-12-28 10:59:00"` 都是 **0 行**（不带 `-q` 时
   journalctl 会打一行 `-- No entries --`，`wc -l` 把它数成 1），而 `--since "2026-12-28 10:59:00"`
   与整 boot 行数相同（8,906,979），即卡死期间的内核消息全部堆到最后那 102 秒才落盘。一轮 OOM 转储约
   20 行，按 9.2 万次/秒乘 102 秒应有近 1.9 亿行，实际只有 890 万行（≈8.7 万行/秒）：差额是内核 printk
   与 journald 的限速丢弃（转储里反复出现 `Missed N kernel messages`），所以这几组数只对量级、不做逐一对账。
3. printk/console 被这个循环占满后，宿主侧用户态被饿死：journald 停写；宿主上全部 systemd timer 的
   「上次激活」停在 12-26 早上（`apt-daily` 08:23:13 是最后一个）；sshd 子进程发不出 banner
   （TCP 能建连、握手超时）；pveproxy 的 `:8006` 不应答。
4. 控制器所在的 CT 在宿主重启前一直活着（HTTPS 可达，12-27 的 `watch` 运行照跑），VM/CT 的数据路径
   不经过宿主用户态——这解释了为什么控制器报 `degraded` 而不是「不可达」。至于同一个内核上 CT 的
   用户态为什么没被一起拖死，未查明。
5. **未查明**：`hostsrv-slice-check.service` 是谁建的、`memory.max` 为什么是 0。**残留风险**：
   `hostsrv.slice` 与 docker 的 drop-in 仍在磁盘上并生效（`docker.service` 的 `Slice=hostsrv.slice`）；
   同样的「切片自检」再跑一次，宿主还可能以同样的方式被钉住。上限设置要由那套构建负载的归属方确认。

## pve-ci 侧的表现

站得住的（证据见 `acceptance-phase1.md` §9）：

- 降级是显式状态：`/healthz`、`/readyz`、`pve-ci info` 报 `degraded:true`；`pve-ci watch` 以 exit 20
  报 `degraded` finding（12-27 12:01:48Z 抽到一次实测；0.1.3 的 detail 只有
  `server reports degraded=true（宿主对账或后端未收敛）`）；审计记一次 `reconcile_failed`。
- 降级期间提交的 run 排队，而不是直接失败或乱跑；到 `queueDeadline`（30 分钟）按 `queue_refused`
  结算（12-26、12-27 两次）。
- 排队没白排：恢复后仍在 deadline 内的 run 被认领并跑完（12-28 的 nightly）。

不够的地方：

- **这次的恢复不是「同进程自愈」**：`mirror_probe` 这条审计只在 `pve-ci server` 启动时写一次，而它
  出现在 03:02:50Z——加上 `pve-ci.service` 的 `ExecMainStartTimestamp` 03:02:49Z、`NRestarts=0`，说明
  补关 `reconcile_recovered` 的是宿主重启带起来的**新进程**（`internal/worker/worker.go:851-855` 的
  「重启后补关」分支）。「同一进程下一轮收敛成功自动清降级」当时生产上没有观测过，只有单测
  （`internal/worker/resilience_test.go:40`
  `TestRunOnceSkipsRoundOnReconcileErrorAndRecovers`）；12-27 另做过一次 PATH 上 `ssh` 替身的本地
  演练，但没有留档（未入库、无输出记录），不作为验收证据。当天晚些时候在 CT110 内用 blackhole
  路由补了两轮生产演练（进程未重启，`MainPID` 全程 142），这条才算闭合——见
  `acceptance-phase1.md` §9.1。
- **发现滞后约 26 小时**：12-26 08:31:45 首次 `reconcile_failed`，到 12-27 10:51（02:51Z）才被读到。
  成因不是「看不见」而是「没去查」：`/healthz`、`/readyz` 在鉴权门之前返回
  （`internal/server/server.go:159-162`），`pve-ci info` 走 GET `/readyz`、不需要凭据，那 26 小时里
  任意时刻打一次都会看到 `degraded:true`。12-26 19:02–19:24 那串拒绝记录（3 条 `authenticate denied`
  与 1 条 `list_clusters denied`）与状态面无关：前者是匿名拒绝，后者是**已过鉴权**后的 403
  `org admin required`（`internal/server/handlers_runs.go:597`），只说明当时有人跑需要管理员的动词、
  没人跑 `info`。本部署的可见面只有 `pve-ci info` 与 watch 写进本机 journal 的 findings（没有出机器
  的投递）——这是定下来的监测方式；但「排障第一步就是无凭据探针」这条得写进手册（已加进
  `docs/operations.md` §1）。
- 已部署的 0.1.3 只给 `degraded:true` 不给原因，要翻 `pve-ci audit --server <url>` 的 `reconcile_failed`
  才看到 `(stderr: Timeout, …)`；而 audit 需要 org 管理员、只回最近 200 行，长时间降级后最早那条
  `reconcile_failed` 可能被挤出窗口。`degradedReason`（PR #5）已在 main，等发版。
- **12-28 那次是运气**：提交 02:34:18Z、deadline 03:04:18Z，宿主 03:01:52Z 才重启、03:02:52Z 才补关
  ——余量只有 86 秒。恢复比 deadline 晚，那一趟回归就整趟丢掉。「降级期间要不要延长 `queueDeadline`、
  或让 nightly 在降级时重投」没有结论，留给决策。
- `deploy/pve-host/selftest.sh` 的 sudoers 检查原先不重定向 stdin：wrapper 在执行**任何**行式动词前都会
  把 stdin 读进参数块（1 MiB 上限）直到 EOF，所以把脚本喂给 `bash -s` 时，余下的脚本会被当 stdin 读走
  （该检查误报 FAIL、后面的用例整段不跑）；在交互终端上则会一直读到 EOF（Ctrl-D），期间敲的每一行都会
  让它变成 `extra input line` 失败。本次修掉（`</dev/null` 并加守卫测试）。

## 行动项

| 项 | 状态 |
| --- | --- |
| `degradedReason` 进 `/healthz`、`/readyz`、`info` 与 watch finding（PR #5，合并 `bcbfb9b`） | 已合 main，未发版 |
| `pve-ci logout --offline`（PR #6，合并 `47a2c22`） | 已合 main，未发版 |
| `install.md` §6/§8 两处修正 + acceptance §8（PR #7，合并 `7c0c713`） | 已合 main，未发版 |
| 宿主恢复后补验：真 VM 全程、`vmbr-ci`/网关、wrapper 受限面、DB→500（登录写路径） | 已补，见 `acceptance-phase1.md` §9 |
| `acceptance-phase1.md` §8.3 第 5 项「降级→自动恢复」 | 已闭合：「重启后补关」由 12-28 宿主重启实测，「同进程不重启自动清降级」由 12-28 两轮 blackhole 路由实测（进程未重启），另有单测——见 `acceptance-phase1.md` §9.1 |
| `selftest.sh` sudoers 检查继承 stdin | 本次修掉（`</dev/null` + 守卫） |
| `docs/operations.md` 补 `degraded` 排查入口，并把「排障第一步是无凭据的 `pve-ci info` / `/readyz`」写成明文；修正 nightly 的投递说法与 `deploy/pve-host/README.md` 的 selftest 覆盖范围 | 本次补（不需要发版） |
| 生产控制器升级到带 `degradedReason` 的构建 | 属发版后动作（升级即验证），不构成发版前置；是否发版由维护者定（12-27 口径「暂不发，还没验证完」） |
| 宿主 `hostsrv.slice` 的残留风险 | **仍未处置**（本仓库不代管宿主 unit，故不在 GitHub 开 issue；宿主与那套负载由维护者本人管）。可复现的缓解动作见本篇「根因」第 5 条（残留风险）：给该 slice 设非零内存下限、或摘掉 `docker.service` 的 `Slice=hostsrv.slice` drop-in、或停用那类 transient 自检单元。要跟踪就记在维护者的宿主运维清单里，本复盘只负责把机制和证据留住 |
| 降级期间 `queueDeadline` 只有 86 秒余量这件事 | 待决策（延长窗口 / 重投 / 维持现状） |
| `pve-ci-nightly.timer` 的 `02:30` 按容器时区解释（生产 CT 是 UTC → 北京 10:30），文档原先把它当「低峰/夜间」讲 | 本轮已把 `install.md` §4.2、`docs/operations.md` §1、该 unit 与 `nightly.sh` 的头注释改成按容器时区的真实说法；**要不要把窗口挪到北京凌晨**属部署变更（改 `OnCalendar` 或容器时区），待维护者决定 |

## 证据索引

- 控制器审计（`pve-ci audit --server <url>`，需 org 管理员；库里是 `audit_log` 表，`at` 为 ns）：
  `reconcile_failed` 2026-12-26T00:31:45.045841Z（`detailJson.error` = `QmList: ssh qm-list failed:
  exit status 255 (stderr: Timeout, …)`）、`mirror_probe` 03:02:50.485917Z、`reconcile_recovered`
  2026-12-28T03:02:52.142346Z。**1.656 秒是「探针落库→补关」的间隔**，不是「启动→补关」：服务启动是
  03:02:49Z，到补关约 3.1 秒（起点只有秒级精度，故这个数是约值）。`mirror_probe` 由 server 启动时的
  后台探针写（`cmd/pve-ci/server_cmd.go:138` 的唯一调用点，串行三个 SSH 动词），本身晚于进程启动，
  拿它当「启动」锚点会系统性偏晚；`ExecMainStartTimestamp` 只有秒级，所以别用「03:02:48 CT 起 /
  03:02:49 服务起 / 03:02:50 探针」这三个秒级读数去推先后，要推就用审计 `at` 的亚秒值算。
  同一张表里还有三次 `submit_run`（12-26 / 12-27 / 12-28 的 nightly）。
  **`queue_refused` 不是审计动作**：**降级事故**在审计里只写 `reconcile_failed` /
  `reconcile_recovered` 两条（`internal/worker/worker.go:828`、`:855`）；worker 另有别的审计
  （`reap_destroy_issued`/`reap_destroy_failed` 在 `internal/worker/reap.go:153`、`:216`，
  `reconcile_iso_sweep`/`orphaned_vm` 在 `internal/worker/reconcile.go:186`、`:383`）。两次队列超时的
  证据在 run 上——`pve-ci run get` 的 `verdict.failureClass=queue_refused`（`run wait` 退 22），
  run id 见 `acceptance-phase1.md` §9.1。
- 同进程自愈演练（12-28，CT110 内；下面的 205/206/207/208 是 `audit_log.id`，`pve-ci audit --server <url>`
  不回 id 字段。取 id 用库属主的只读连接，SQL 一起给全——用 `sudo -u pve-ci` 是**最小权限**：诊断只要
  读，就不该动用能写整个状态目录的身份。换写法本身不省风险：CT110 的 sqlite 3.40.1 实测 `-readonly`
  与 `file:…?mode=ro` 行为一致，两者都 rc=0 并都会重建 `-shm`）：
  `pct exec 110 -- sudo -u pve-ci sqlite3 -readonly /var/lib/pve-ci/ci.db "SELECT id,at,action,result FROM audit_log WHERE action LIKE 'reconcile%' ORDER BY id DESC LIMIT 10;"`
  审计 205/206（`reconcile_failed` 09:30:54Z → `reconcile_recovered` 09:33:56Z）与 207/208
  （09:39:04Z → 09:40:06Z）；`/readyz` 打点加路由 09:38:11Z → 53 秒后 `degraded:true`、撤路由
  09:39:04Z → 63 秒后 `degraded:false`；全程
  `systemctl show pve-ci.service -p MainPID -p NRestarts -p ExecMainStartTimestamp` 为
  `MainPID=142`、`NRestarts=0`、`03:02:49 UTC`。命令形状写在 `acceptance-phase1.md` §9.1——那一块是复评后
  加固过的版本（探针命令里的 `2>/dev/null` 去掉了、加了失败提示与 `NOT seen` 分支；`trap` 行仍带
  `2>/dev/null`），不是 12-28 当时的逐字原文。
- 宿主侧（出事时的 boot id = `4123964b318149f89c1ab391cb262fb5`；下面的读数都写成 `-b <boot-id>`，
  `-b -1` 只在宿主没再重启时才指向出事那次 boot）：`journalctl --list-boots`
  （该 boot 覆盖 12-22 16:57:13 → 12-28 11:01:26，期间无重启）。内核日志计数一律带 `-k -q`
  ——不加 `-q` 时 journalctl 空结果也会打一行 `-- No entries --`，被 `wc -l` 数成 1 行（12-28 在宿主上
  实测过这个形状：`journalctl -b <boot-id> -k --since "2026-12-27 05:00:00" --until "2026-12-27 05:01:00"`
  输出正好一行 `-- No entries --`，同一窗口加 `-q` 后 `wc -l` = 0；两次的 journalctl 自身退出码都是 0，
  所以别用退出码分辨「没条目」）：
  `journalctl -b <boot-id> -k -q | wc -l` = 8,906,979（18:30 CST 与 19:50 CST 两次同数，此后不再增长）；
  当天更早首次实测同一条得 8,050,221，**那次的确切时刻没记**，两次差 856,758 行；「重启后 journald 还在
  补写上一 boot 的条目」是推断，没有 journal 文件的轮转/写入记录佐证——要把它变成事实，得比对
  `/var/log/journal/<boot-id>/` 里用户态与内核 `.journal` 文件的 mtime（未做）——
  `--since "2026-12-28 10:59:00"` = 8,906,979（与整 boot 同数）、
  `--since "2026-12-28 10:00:00" --until "2026-12-28 10:59:00"` = 0、
  `--since "2026-12-28 00:00:00" --until "2026-12-28 10:00:00"` = 0 —— 也就是**整个 boot 除了最后那
  102 秒，一条内核日志都没落盘**（卡死从 08:28 起，含卡死前的几个小时同样是 0）；第一条
  ≥10:59:00 的内核条目打在 **10:59:44**，最后一条在 11:01:26，890 万行全挤在这 102 秒里。另有 `systemctl list-timers` 的「上次激活」、`last -a -F`、
  `ls -la /etc/systemd/system/`（slice 与 drop-in 的 mtime）、`free`/`vmstat` 当前无 OOM。
- 控制器容器：`pct config 110`（`onboot: 1`）、`systemctl show pve-ci.service
  -p ExecMainStartTimestamp -p NRestarts`、`journalctl -u pve-ci-watch.service`（12-27 12:01:48Z 的
  `degraded` finding 与 exit 20；容器时区是 UTC，`journalctl` 默认按本地时区打点）。
- 验收补证：`deploy/lxc/acceptance-phase1.md` §9。
