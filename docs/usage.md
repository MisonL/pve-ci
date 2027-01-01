# 使用者手册

面向两类人：把项目接上 pve-ci 的**维护者**，以及每天提交/读结论的**提交者与 agent**。
部署控制器本身不在这里（见 `deploy/lxc/install.md`），日常运维在 `docs/operations.md`。

命令都假设你已经能用零旗标打到服务端：要么 `pve-ci login` 过（会话 12 小时到期、空闲 2 小时失效），
要么环境里有 PAT（`PVE_CI_SERVER` / `PVE_CI_TOKEN` / `PVE_CI_CACERT`）。
登出用 `pve-ci logout`：它先吊销服务端会话再删本地凭据，所以 server 不可达时会失败并保留会话文件——
那种情况下用 `pve-ci logout --offline` 只清本地（0.1.3 及之前的 CLI 没有 `--offline`，会报 unknown flag、exit 2；不发请求，服务端会话不会被吊销，仍活到自己的
TTL。要立刻作废得等 server 恢复可达：本人先 `pve-ci login`（或持 PAT）再 `pve-ci passwd`（需当前口令），
或管理员 `user password`/`user disable` 该账号（不能停用自己）；改口令与停用都会清掉该账号全部会话并吊销其
PAT。`--offline` 不触碰 PAT，吊销 PAT 用 `token revoke`）。

服务端默认是**自签证书**：既没有 `--cacert <server-ca.pem>` 也没有 `PVE_CI_CACERT` 时，只会得到
`x509: certificate signed by unknown authority`（退出码 20）。显式旗标优先于环境变量。
非交互登录时口令从 stdin 读，别写进命令行（`ps` 能看到）。

有几条命令的输出**已经是 JSON**，不接受 `--json`：`info`、`capacity`、`clusters`、`user list`、
`token list`、`project list`——这六条都在旗标解析层被拒，退出码 **2**（stderr 是
`flag provided but not defined: -json`）。`run logs` 与 `run artifacts` 是流式字节，它们自己
拒绝 `--json`，退出码 **30**、提示写「输出是流式字节，没有 JSON 形态」。两个码都表示「改命令行」，
不是 run 的结论——码表见 `skill/references/errors.md`。

## 1 先弄清角色

服务端有两层角色：**组织角色**（账号本身）和**项目角色**（你在某个项目里能干什么）。
PAT 的有效权限是 `min(令牌角色, 项目角色)`，org 管理员不受项目角色下限约束。

| 项目角色 | 能做什么（`internal/auth/roles.go`） |
| --- | --- |
| `viewer` | 读 run、读日志 |
| `runner` | + 提交 run、取消自己的 run |
| `maintainer` | + 取消别人的 run、发布 ci.json、读审计 |
| `admin` | + 管理成员、管理项目 PAT、延长现场保留（`--no-destroy` / `--keep-on-failure`） |

组织角色只有 `viewer|runner|admin` 三种（`user add --org` 会拒其它值）；`maintainer` 只是项目角色，
拿它建号会得到一个组织权限全空的账号。**runner 不能发布 ci.json**——这条边界故意挡住
「agent 自己改断言再跑绿」，配置由人发布，agent 只拿 sha 提交。
**org 管理员绕过项目角色**：鉴权先看 org 角色，是 admin 就放行所有项目动作（`internal/server/server.go` 的 `can`），
所以上表里的「项目 admin 才能做」的事，org 管理员不做成员也能做。

有几件事不是项目角色管的，走 org 管理员：`user *`、`project create|delete`、`cluster add`、
`clusters`（清单含节点地址）、`token list --all`、`reap`、`audit` 的服务端读权限（需 `read_audit`，
maintainer/admin 有）。

`project delete` 是**不可逆**的：它会连带删掉该项目在 `ci.db` 里的全部历史（runs / event / lease /
vm_allocation / run_attempt / tokens / ci_configs / source_snapshots 等，完整清单见
`internal/store` 的 `DeleteProject`），handler 之后还会触发快照 GC：保留期按快照文件**自身的
mtime** 计、不按删除时刻起算——删除时已超窗且无 DB 引用的文件当次即回收，没超窗的才留到超窗后被收，
所以删项目不等于有一段以删除时刻起算的恢复宽限期。

按「预览 → 确认 → 执行」三步走：

1. `pve-ci project delete --id <id> --dry-run` 打印这次会带走多少行（按 `DeleteProject`
   级联的每张子表分别计数，与代码里的级联清单逐项对应；被删的项目行本身由输出里的
   `project` 字段点名，不另计一个 1，所以**别把这些字段相加当总行数**），
   **一个 DELETE 都不发**，也不需要 `--yes`/`--confirm`。
2. `pve-ci run list --project <id>` 核对确实是该项目（预览只给数字，不给内容）。
3. `pve-ci project delete --id <id> --yes --confirm <同一个项目号>` 才真的执行——`--confirm`
   里的 `<id>` 必须与 `--id` 逐字相同（大小写与空白都算）。

这道确认门在 CLI 层：直接调 `DELETE /v1/projects/{id}` 不受它约束（服务端侧的确认字段/审批流属
二期，见 `docs/operations.md` §6）。

预览读的是新的 `GET /v1/projects/{id}/impact`。打在还没升级的服务端上会 404，CLI 以 30 退出，
**并且不会接着发 DELETE**——「读不到预览」不等于「没有东西要删」。

## 2 接入一个新项目

按顺序做，每步都有可核对的输出：

1. 建项目（org 管理员）：

   ```sh
   pve-ci project create --id hello-win --name hello-win
   pve-ci project list          # 期望：列表里出现该 id
   ```

2. 把人/agent 加进项目：

   ```sh
   pve-ci user list                          # 拿到 user id
   pve-ci project member add --project hello-win --user <id> --role runner
   pve-ci project member list --project hello-win
   ```

   账号不存在就先建：`pve-ci user add --name <account> --org runner`（口令从 stdin 读，至少 8 个字符）。
   停用/启用：`user disable|enable --id <id>`。停用会连带吊销该账号的会话与 PAT。

3. 发一枚项目 PAT 给 agent：

   ```sh
   pve-ci token create --project hello-win --role runner --out /etc/pve-ci/agent-runner.env
   ```

   `--out` 以 0600 + O_EXCL 写文件，stdout 只打印 `id=`。不带 `--out` 会把明文打到终端——
   它会进 transcript 和工单，别那样用。

   **这条命令只能给"你自己"铸 PAT**：服务端按调用方 subject 建令牌，没有 `--user`，而铸令牌又要求
   调用方在该项目上有 `manage_tokens`（project admin 起）——所以 runner 账号无法自助签发，实测
   403 `manage_tokens required`。后果是审计归因：**由管理员铸出的 PAT，它的 run 记在管理员名下**
   （`run get` 的 `actor` 会是 `u_admin`），多个 agent 共用就分不出谁提的。
   要每个 agent 独立归因，现在的路是给每个 agent 建账号、让它自己 `pve-ci login` 用会话提交
   （实测两个账号各自提 run，`actor` 分别是 `u_admin` 与 `u_ci-agent-b`）；PAT 留给"一台机器/一个
   服务身份"用。给别人的账号铸 PAT 需要 `token create --user`，一期没有，已登记为二期待办
   （`docs/operations.md` §6.10）。清点与吊销：

   ```sh
   pve-ci token list --project hello-win
   pve-ci token revoke --project hello-win --id <t_id>
   ```

4. 准备 `ci.json`（一份项目一份，见 `examples/hello-win/ci.json` 与 `examples/README.md`）
   和源码 tar。**tar 的根目录必须是被测项目目录**，而且不要把版本库与构建产物打进去：

   ```sh
   tar -C examples/hello-win --exclude .git --exclude node_modules \
       --exclude dist --exclude build -cf /tmp/src.tar .
   ```

   快照有体积上限：服务端配置 `maxSourceBytes`，默认 **256 MiB**。`snapshot upload` 先向服务端取
   上限（`GET /v1/limits`）再传，超限就在本地报「…超过服务端上限…；未上传」并退 30（stdin 喂进去
   的按流计数，同样退 30），绕过 CLI 直传则是 413。一个带 `.git` 的目录很容易越线——**处置是把这些
   排除项留在 tar 命令里，而不是去调大上限**：上限同时护着控制器的磁盘和快照回收。

5. 发布配置：

   ```sh
   pve-ci config publish --project hello-win --file examples/hello-win/ci.json
   # 输出：<服务端记录 sha> (local <文件 sha>)
   ```

   下一步的 `--config-sha` 填**第一个** sha（服务端记录号）。填括号里那个会得到
   `config_invalid`——这是最常见的接错点。

   配置已经由人发布过时，agent 不必也不该去发布：`pve-ci config list --project hello-win`
   按发布时间倒序列出 sha，**第一条**就是要填的那个。runner PAT 能读这份列表，读不到配置原文
   （`raw` 字段需要 publish_config），所以既拿得到提交所需的信息，也改不了断言。

   这条边界有代价，用之前要知道：**runner 在提交前看不到会跑哪些断言**。它只能拿到 sha，
   拿不到步骤清单、期望值、超时与 `env`。所以三件事要按这个顺序接受：
   ① 想知道断言就去找 maintainer，或读项目仓库里那份受版本控制的 `ci.json`（那是人的权限，
   不是 runner 的）；② 断言与服务端的 sha 不一致时不会在提交时被拒，而是在 run 结束后表现为
   `test_failed`（退出码 10）——服务端按它记录的那份配置跑，不按你脑子里的那份；
   ③ 事后核对的入口是 `pve-ci run get --run-id <id> --json` 的 `verdict.steps`
   与 `pve-ci run events --run-id <id>`，那里能看到实际跑过的步骤 id 与各自结论。
   换句话说：改不了断言，但也别指望能在跑之前自查断言。这是同一条设计的两面，不是漏了什么。

6. 上传快照并提交：

   ```sh
   pve-ci snapshot upload --project hello-win --file /tmp/src.tar
   # 输出：tarSha=<…> contentSha=<…>
   pve-ci run submit --project hello-win --tar-sha <tarSha> --config-sha <服务端 sha>
   ```

   提交必须带幂等键（CLI 每次随机生成，`--idempotency-key` 可显式指定以便安全重试同一笔提交）。
   同一份 tar+config 且已有 run 在排队或运行时，worker 会把它合并到同一个执行上：后来的 run 作为
   follower 挂靠（`run get` 里能看到 `attachedTo`），leader 结束时把同一份 verdict 复制给它；
   要关掉合并就 `--coalesce=false`。
   另一方面，若 ci.json 开了 `policy.reuse.resultCache` 且产物一致，worker 会在**建 VM 之前**直接判
   `no_change`（退出码 5、不克隆 VM）；要看真实执行就加 `--force`（只绕缓存，不绕断言）。

7. 取结论：

   ```sh
   pve-ci run wait --run-id <id> --timeout 15m
   pve-ci run get --run-id <id>
   ```

   `passed` 退出码 0；失败分类见 §5。

## 3 日常使用

```sh
pve-ci run list --project hello-win                      # 默认最近 50 条
pve-ci run list --project hello-win --limit 20 --offset 20   # 翻更早的
pve-ci run get --run-id <id>                             # verdict（含 steps 与 failureClass）
pve-ci run events --run-id <id>                          # 事件流（含状态迁移）
pve-ci run logs --run-id <id> --step <step-id>           # 服务端已脱敏的步骤日志
pve-ci run artifacts --run-id <id> --out /tmp/a.tar      # 归档 tar（每份 run 一份）
pve-ci run cancel --run-id <id>                          # 发取消请求，结论由 run wait/get 反映
pve-ci capacity                                          # 水位与在跑的分配 + 队列概览（深度/队首已排时长）
```

排队相关的几点口径：

- **`run submit --priority <0-10>`**（可选，默认 0）：服务端取队首的公式是
  `eff = priority + 已排队小时数`，封顶 10；所以 10 并不会"插到最前"，只是不再被 aging 追平。
  越界在客户端退 30、服务端 422 `bad_priority`（都不静默截断）。**合并路径也有效**：提交因输入
  相同被挂靠成 follower 时（`attachedTo` 非空），你的优先级会抬到队首那条 leader 上（只升不降）——
  否则 `--priority` 在合并场景里静默失效。**leader 已经在执行时不抬**：那一轮已经开始，
  priority 不再参与选取，抬上去只会让 `run get` 显示一个对调度无效的数。
  状态条件写在 `RaisePriority` 的 UPDATE 里，所以「读 leader 快照」与「落笔抬升」之间的
  竞态已消除；只剩一条更窄的窗——leader 已被领走但还没从 queued 落成 running 时，
  仍可能抬到一条即将开跑的 run 上，那条 priority 同样不参与本轮选取（无害，只是回显的数
  对已开始的这轮不起作用）。**兼容性**：这是本版本新增的请求字段，不带它时请求体
  与旧版逐字节一致；打在还没升级的服务端上会被未知字段规则拒成 400 `bad_request`
  （实测旧服务端回的是通用报文 `invalid JSON body`，**不点名** `priority`，见
  `deploy/lxc/acceptance-phase1.md` §12）。
- **eff 打平时先来先服务**：`NextQueued` 按 `created_at`（再按 id）决胜，不再取决于入库顺序；
  同项目同一小时提交的多条 run 因此有确定的先后。
- **看排队：两个入口同一个口径**。`capacity` 的 `queue` 段里 `depth`、`headQueuedForSeconds`
  与 `run get` 的 `queueDepth`/`queuePosition` 都按**整个集群的队列**算（串行 lane 下你的等待
  确实取决于所有人的 run，按项目算会低估）；`scope:"cluster"` 把这个口径写在响应里。
  自己项目内的条数看 `yourDepth` 与 `byProject`（两个视图同出一次读，`yourDepth` 不可能大于 `depth`）；`headRunId`/`headProject` 只在你有权读该项目时出现。
- **被挂靠的 run 也报排位，报的是它等的 leader 的排位**：follower 自己不在候选集里
  （`attached_to` 非空被排除），但它要等的时间就是 leader 的时间，所以 `queuePosition`/`queueDepth`
  取 leader 的值——合并键含项目，leader 与它同项目，可见性与这条 run 本身一致。
- **`run get` 没带排位字段的几种正常情况**（都不是故障）：该 run 已是终态（给个 0 会被读成
  「排在第 0 位」）；排队中的 run 已被 worker 领走但还没落 state（租约未过期不参与选取）；
  被挂靠的 run 其 **leader 已经在跑、已终态但结论还没复制回来、或正处于 `unreachable`**
  （这几种 leader 都不在候选集里，排位自然没有；`settleQueuedFollowers` 会明确让
  unreachable 的 follower 继续等）。是否属于「读不到」不要靠排除法猜：**看响应里有没有
  `queueStatus:"unavailable"`**，那才是显式标记。**读不到队列是另一回事**：那种情况响应会带 `queueStatus:"unavailable"`
  （服务端同时留日志），不会被读成「没在排队」——排位与队列长度取自同一次读，
  所以也不会出现「排第 4 / 共 2 条」这种两次读夹着状态变化拼出来的自相矛盾数。
- **优先级没有配额护栏**：任何有 `submit_run` 的角色都能提交 `--priority 10`，反复提交会把别人
  的排队时间推后（对方靠 aging 追平最多要 10 小时）。一期没有按项目的公平份额，属已知边界，
  与配额/多集群一起在二期处理（见 `docs/operations.md` §6.2）。

step id 从 `run get` 的 `verdict.steps` 或 `run events` 里取。`capacity` 的 `allocations` 有两种空值：
org 管理员在没有分配时看到 `null`，其余角色看到 `[]`——按长度判断时别把两者当不同状态。
归档与日志都有保留期（失败归档按天保留、
日志轮转 50MiB/5 份/14 天，源码快照无引用且超 7 天回收），要长期留存就把 tar 拉走。

### 只读 Web UI

入口 `https://<host>:8165/`，登录页 `/login`（同一套账号口令，走会话 cookie）。每行给出 run、项目、
状态、结论、`config`（这次跑的是哪份已发布配置：前 12 位，完整 sha 在单元格 title 里）与开始时间；
时间取 `startedAt`，排队中的 run 显示 `-` 而不是提交时间。它读的就是上面这些 `GET /v1/runs` 字段，
没有额外权限面，也没有任何写入口——发布配置、取消 run、管成员仍然只能走 CLI。
服务端早于 0.1.1 时 `config` 列显示 `-`（那时 run 摘要还不带 sha）。

## 4 给 agent / CI 接入

```sh
install -d -m 700 ~/.config/pve-ci
# 内容：PVE_CI_SERVER / PVE_CI_TOKEN / PVE_CI_CACERT，来自 token create --out
chmod 600 ~/.config/pve-ci/agent.env
set -a; . ~/.config/pve-ci/agent.env; set +a
```

之后所有命令零旗标可用。agent 侧的开场检查（四条，runner PAT 全部跑得通）：

```sh
pve-ci info          # 版本/契约号/degraded；降级时还有 degradedReason（脱敏后的收敛失败原文）
pve-ci project list  # 项目名以这里为准
pve-ci capacity      # 凭据有效 + 水位
pve-ci run list --project <p>
```

注意事项（都实测过）：

- `run list` 对**不存在的项目名也返回空数组、退出码 0**。项目名一律先 `project list` 核对。
- 一期 worker 是**串行**的：一次只认领一个 run，其余排队。`capacity` 里看到自己的分配在跑、
  别的项目在排队是正常状态，不是卡死。排队超时会判 `queue_refused`（退出码 22）。
- 不要用 `pve-ci status` 判断服务端现状：它读的是本机 v1 账本。server 部署下（本机是控制器，**或**存过
  server 会话 / 设了 `PVE_CI_SERVER`）它会 exit 30 并指向 `run list`；0.1.3 及之前只在控制器上拒，
  工作站上 exit 0 返回陈旧账本。
- 不要为了「先跑通」绕过 CLI 直接调 HTTP/ssh/qm/pvesh——审计与脱敏都在 CLI 与服务端出口上。
- **agent skill 只随仓库分发**：GitHub Release 里是裸二进制，不带 `skill/`。所以装 skill 之前
  必须先取到源码，两条路：

  ```sh
  git clone https://github.com/MisonL/pve-ci && cd pve-ci && pve-ci skill install
  # 或只要一份源码归档（Release 页的 Source code，含 skill/）；<版本> 用你要配的 CLI 版本：
  curl -fsSL -o /tmp/s.tar.gz https://github.com/MisonL/pve-ci/archive/refs/tags/v<版本>.tar.gz
  tar -xzf /tmp/s.tar.gz -C /tmp && pve-ci skill install --source /tmp/pve-ci-<版本>/skill
  ```

  `pve-ci skill install` 在 `~/.claude/skills/pve-ci` 建一个**指向源目录的软链**
  （`--agent codex` 则落到 `~/.codex/skills/pve-ci`）。要一份源给多个 harness 共用，就显式指定落点：
  `pve-ci skill install --target-dir ~/.agents/skills/pve-ci`，再从各 harness 的 skills 目录软链过去
  ——别在每个 harness 里放副本，否则版本会各自漂。装完用 `pve-ci skill check --dir <路径>` 验契约号
  （不带 `--dir` 时它检查自动找到的仓库 `skill/`），`skill where` 打印那个源目录。
  找不到源目录时这三条都不再报成功：`skill where` / `skill install` 退 30 并给出上面两条取源码的路，
  `skill check` 退 1 并把同样的提示拼进报错。此前 `skill install` 会建一条指向不存在目录的悬空软链、
  打印 `installed` 然后退 0——只有 `skill check` 会露馅。
  同一条坑在装完之后仍然成立：**装的是软链，源目录删了就等于 skill 没了**。用源码归档装时把归档
  解在长期位置（例如 `/usr/local/share/pve-ci-<版本>`），别留在 `/tmp`；怀疑时装完立刻
  `pve-ci skill check --dir <落点>` 验一次。

## 5 退出码与结论怎么读

| 退出码 | 含义 | 该怎么办 |
| --- | --- | --- |
| 0 | `passed`，或命令成功 | — |
| 5 | `no_change`（命中缓存） | 结论是上次那轮的，需要真实执行就 `--force` |
| 10 | `test_failed` / `test_timeout` / `build_failed` | 断言或构建真失败了；`test_failed` 永不自动重跑 |
| 20 | `infra_failed` / `infra_timeout` / `aborted` / `build_infra_failed` / `cancelled` | infra 类会按预算自动重试；先看 `run logs`，不要盲目重提 |
| 22 | `queue_refused`（排队超时） | 看 `capacity` 与串行 lane，必要时改 `queueDeadline` |
| 30 | 用法错误、`config_invalid`、HTTP 4xx | 参数/权限问题，重试不会变好 |
| 40 | v1 `preflight` 未就绪 | server 模式下这个码属预期（见 skill 的 preflight 说明） |
| 50 | 服务端 `internal` | 报 issue，附 run id 与 `run events` |

401 `unauthenticated` 是凭据过期，403 `forbidden` 是角色不够：两者都要**换凭据或找人**，
不是重试。完整码表与 failureClass 语义见 `skill/references/errors.md`。
`run wait` 还有一条失败关闭：服务端返回的结果不是 `done`、或结论缺失/JSON 解析不了，一律按 20 退出
（`cmd/pve-ci/client_cmd.go` 的 `waitExitCode`）——拿不到明确结论时不会给你 0。

## 6 现场保留与危险动作

- `--no-destroy` / `--keep-on-failure` 需要项目 `admin` 的 `extend_retention`，并且要用户明确同意后才用：
  保留的 VM 会占住 lane，现场只读日志、不要登进去操作。
- 回收泄漏资源：`pve-ci reap --server <url> --dry-run` 预览；`--execute` 有代码级门禁
  （交互会话直接拒绝，非交互需 `PVE_CI_SCHEDULER_ROLE=scheduler`）。
- 归档内容默认脱敏（主机地址、MAC、SID、token、口令不落原文）。贴给别人之前自己再看一遍。
