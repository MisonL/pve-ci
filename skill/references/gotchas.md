# 环境坑

- 开场检查按模式分：v3 server 模式用 `pve-ci info` / `pve-ci project list` / `pve-ci capacity` /
  `pve-ci run list --project <p>`（runner PAT 跑得通的就是这四件）；
  `pve-ci preflight` 只属于 v1 本地流程，在工作站上跑它必然 exit 40（`pvesh-get: command not found`，
  宿主动词只在控制器到宿主的 `pve-ci@host` 强制命令通道里可见），别当环境故障去修。
- `pve-ci status` / `logs` / `vm destroy` / `spare` 在 server 部署下 exit 30 失败关闭，并给出对应的 server
  动词；`pve-ci run` 不带 `--local` 同样被拒（它按本机 config 直连宿主 clone VM，会绕过 server 的归属视图
  与车道记账）。判定条件是「本机是 server 宿主」**或**「这台机器接入过 server」（`client.json` 存过会话，或环境里有
  `PVE_CI_SERVER`）——0.1.3 及之前只判前者，所以工作站上 `status` 会 exit 0 把本机陈旧账本（旧项目的 run）
  当成现状。确需走 v1 本地路径：`run --local` / `reap --local`，或 `pve-ci logout` 清掉会话、unset `PVE_CI_SERVER`。
  控制器失联时在线 `logout` 会 exit 20 并保留会话文件（它先要打到服务端），那条退路当场失效——
  加 `--offline`（0.1.3 及之前的 CLI 没有该旗标，会 unknown flag、exit 2）只清本地凭据、不发请求；
  服务端那份会话不会被吊销，要立刻作废得等 server 可达后由本人先 `pve-ci login`（或持 PAT）再
  `pve-ci passwd`（需当前口令），或管理员 `user password`/`user disable` 该账号（不能停用自己）。
- 凭据时效：会话 12h 到期、空闲 2h 失效（`internal/auth/auth.go`），PAT 默认 90 天。agent/无人值守走
  PAT（`--token` 或 `PVE_CI_TOKEN`）；撞 401 是重新登录或换 PAT，不是服务端坏了。
- `pve-ci login` 必须带 `--cacert <server-ca.pem>`（自签证书），否则 exit 20 报
  `x509: certificate signed by unknown authority`；非交互登录时口令从 stdin 读。
- server 模式几个命令的旗标不一致，照抄会 exit 2：`clusters` / `capacity` / `user list` / `token list`
  输出本身就是 JSON，**不接受** `--json`；`run logs` / `run artifacts` 是流式字节，`--json` 明确拒绝。
- 源码快照有体积上限：服务端 `maxSourceBytes`，默认 **256 MiB**。`pve-ci snapshot upload` 先取上限
  （`GET /v1/limits`）再传，超限在本地就报「超过服务端上限…；未上传」并 exit 30（不是 20，重试不会变好）。
  一个带版本库的目录很容易越线，所以打 tar 时要排除，而不是把上限调大：
  `tar -C <项目> --exclude .git --exclude node_modules --exclude dist --exclude build -cf /tmp/src.tar .`
  （`deploy/lxc/nightly.sh` 用的就是这组排除项）。上限护着控制器磁盘与快照回收，调大要改服务端配置并重启。
- skill 只随仓库分发：**GitHub Release 里是裸二进制，不含 `skill/`**。在没有仓库检出的机器上跑
  `pve-ci skill install` 或 `skill where` 会 exit 30 并给出获取方式，`skill check` exit 1——这不是环境坏了。
  取源码两条路：`git clone https://github.com/MisonL/pve-ci`，或下载 Release 的 Source code 归档
  （`https://github.com/MisonL/pve-ci/archive/refs/tags/v<版本>.tar.gz`，里面有 `skill/`），
  再 `pve-ci skill install --source <解出来的 skill 目录>`。装完用 `pve-ci skill check --dir <落点>` 确认契约号。
- 项目 id 用 `pve-ci project list` 取（非 org 管理员只看到自己参与的项目）。别用
  `run list --project <名字>` 判断项目是否存在：未知项目名同样返回 `[]`、exit 0（服务端 ListRuns
  不校验项目），打错名字会被读成「没有 run 在跑、通道空闲」。
- `run submit --config-sha` 取 `pve-ci config list --project <p>` 的**第一条**（服务端按发布时间倒序，
  第一条就是当前生效配置）。自己算哈希是错的：`config publish` 输出括号里 `(local ...)` 那个是 ci.json 的
  文件哈希、不是服务端记录号，填它会 `config_invalid`。ci.json 由有 publish_config 角色的人发布，
  runner PAT 发不出去（403 是有意边界，别绕）——但 runner **读得到 sha**，不需要人把值口头传过来。
- 本机 agent 的凭据在 `~/.config/pve-ci/agent.env`（0600：`PVE_CI_SERVER` / `PVE_CI_TOKEN` /
  `PVE_CI_CACERT`）：用 `set -a; . ~/.config/pve-ci/agent.env; set +a` 注入，别 cat、别回显、也别把
  token 值写进 `--token` 命令行（`ps` 看得到）。PAT 与会话并存时 PAT 优先，会话凭据不会外发到别的 server。
- 跨 harness 的 skill 位置：源在 `~/.agents/skills/pve-ci`（软链到仓库 `skill/`），`~/.claude/skills`
  与 `~/.codex/skills` 各自软链过去；用 `pve-ci skill check --dir <路径>` 逐个验证。别在 harness 目录里
  放副本（会跟仓库漂移）。
- `pve-ci audit` 取服务端审计必须显式带 `--server <url>`：不带就落回 v1 本机/宿主路径，报
  `ssh-audit: command not found` 并退 20，看起来像基础设施故障（`reap` 同理，远程目标必须显式给）。
- 审计条目只记 `actor`（PAT 的主体）与 run id，不记 token id。多个 agent 共用一枚 PAT 时分不清是谁提的；
  要按 agent 归因就各自发一枚项目 PAT（`pve-ci token create --project <p> --role runner --out <文件>`），并保留签发记录。
- `pve-ci token create` 不带 `--out` 会把 PAT 明文打到 stdout——它会进终端记录、工单和 agent transcript
  （本机发生过一次，那枚令牌当场吊销重铸）。给 agent 发凭据一律用 `--out`：写 0600 文件、stdout 只留
  `id=`；`--out` 用 O_EXCL，目标文件已存在就 exit 30 不覆盖，换路径或先移走，别加 `>` 重定向绕过它。
- `pve-ci passwd` 成功后**该账号的会话和全部 PAT 当场失效**（服务端原子吊销）：自己会被踢出，agent 侧必须
  重发 PAT，否则下一条命令 exit 30 `unauthenticated`。别把它当成「改个口令而已」。
- `pve-ci run list` 默认只给最近 50 条（服务端上限 200，`--limit` 只能在 1..200 里调）：更早的记录用
  `--limit` 配 `--offset` 翻页，排序是 `created_at DESC` + 入库序。列表里没有 ≠ 没跑过，先翻够或按 run id 直查。
- `pve-ci info` 的 `degraded:true` 表示服务端自己认定后端不可用（store 或宿主对账失败）。这时提交 run
  大概率 `infra_failed`——先报人，别用重试把队列填满。它无需凭据，是新机器上验证连通性的第一条命令。
  降级时响应还带 `degradedReason`（服务端算好的那次收敛失败，按统一口径脱敏，宿主地址显示为
  `[REDACTED-IP]`）——先读它再决定去找谁：`Timeout, server … not responding` 是宿主 sshd 不应答，
  与「存储读失败」是两件事。要完整事故线（`reconcile_failed` → `reconcile_recovered` 的时间与原文）用
  `pve-ci audit --server <url>`，需要 org 管理员。
  旧版 server 的 `/readyz` 只有 `status`/`degraded`，没有 `version`/`contract`/`degradedReason`：`info` 与 `watch` 都
  不会因此判故障，但也确实拿不到版本——别把「没有 contract 字段」读成「契约不一致」。
- 哪些命令 runner PAT 一定撞 403（这些是设计边界，不是故障）：`clusters`（集群清单含节点地址，org 管理员
  专用）、`user list`、`token *`、`project create|delete`、`config publish`（需 publish_config）。
  能用的发现类命令是 `info` / `project list` / `capacity` / `run list` / `whoami` / `config list`
  （后者只回 sha 与时间，配置原文 `raw` 仍要 publish_config 才看得到）。
- 一期每份 run 只有一份归档：`GET /v1/runs/{id}/artifacts/{n}` 的路由带序号，但服务端只服务 `n=1`
  （其余 404）。CLI 因此不暴露 `--index`——一个只有合法取值的旗标是假完备，别在文档或脚本里写它。
- guest 输出编码不假定 UTF-8：日志按声明编码解码；PS1 必须 UTF-8 BOM。

- QGA exec-status 终态只可读一次；读到 rc=29/PID 不存在 = unknown，不得臆断通过。
- qm guest exec 异步模板禁止 --timeout（qm 直接拒绝）。
- pvesm path 只接受完整 volid（hdd:iso 会报 255）。
- clone 没有 --tags 参数；tags/protection 要在 clone 后 qm set。
- destroy 后 config 消失不代表卷已回收；以卷清单核对为准。
- 别在 Mac 睡眠/断电窗口跑长任务；supervisor 每分钟兜底，但 run 优先。
- 同一步骤集内禁止多步共用同一 logPath：见证头可校验，但正文串味会污染 notContains 断言（引擎无法区分内容归属）。
- 构建步骤的限时在构建机上生效：步骤体写成 `.pve-ci-step-<n>.sh` 由前台 coreutils `timeout -k 5 <secs>`
  执行、跑完即删；`build[].timeout` 必须 ≥1s，更小或解析不了的写法判 `config_invalid`（不重试）。
  别改回后台 `sleep` 监视器——Windows OpenSSH 要等所有子进程退出才关会话，挂住的步骤会把连接占到整步
  超时并被误判 `build_infra_failed`（真机 180s 假超时）。未跑满时限就以 124/137 退出时报
  `exited with code`，不自称超时。
- guest 路径命名契约分两套谓词，不要混用：
  - `logPath`、`stdoutLog`、`assert.fileExists`/`fileAbsent`、`assert.recordProbe`（拼在
    `C:\ci\evidence\` 下）、`assert.powershell.script`（拼在 `C:\ci\` 下）与 guest 读路径
    （file-read/FileReadAll）都在 ci.json 解析期过 `internal/guestpath`：只接受 `C:\ci\` 下规范路径，
    每段严格 ASCII 白名单 `[A-Za-z0-9._+-]`——`..` 段、空段、段尾 `.`/空格、冒号（Win32 备用数据流）、
    空格、非 ASCII、控制字符以及 `` " ' ; $ & | < > ` * ? [ ] `` 一律拒绝。区别只在传输层：
    `logPath` 作为 `qm guest-exec` 的 `-AppLog` argv 元素发送（白名单是 argv 谓词 `reGuestArg` 的子集），
    guest 读路径走 `pvesh` 的 `agent/file-read`，两边共用同一白名单。
  - `stage.to`（ISO 内布局，由 `internal/staging` 校验，不经过 guest argv）允许 `C:\ci\` 或 `C:\`
    下的单层文件名，显式拒绝 `: * ? " < > | [ ]` 与段尾 `.`/空格（`[ ]` 在 Windows 合法，但 PowerShell
    按通配符解释会读错文件），并拒绝覆盖受信 guest harness 的保留名（`run-step.ps1`、`stage-verify.ps1`、
    `pre-checks.ps1`、`watchdog.ps1`、`evidence`、`logs`、`lease`、`step.seq`、`hashes.json`）。
    中间带空格或非 ASCII 的 `stage.to` 能上传，但**读它时** guest 读路径谓词会拒绝——所以 `stage.to`
    也请用白名单字符，别指望转义。冒号在两套谓词里都拒绝。
- products 内容寻址存储的 GC 保留窗 = max(default.json 的 maxCacheAgeHours, 7 天)：若把 ci.json 的缓存窗调得更长，请同步调大 default.json，否则产物可能被 GC 提前回收导致 no_change 失效（不会假绿，只会变慢）。
