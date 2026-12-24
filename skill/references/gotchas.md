# 环境坑

- 开场检查按模式分：v3 server 模式用 `pve-ci clusters` / `pve-ci capacity` / `pve-ci run list --project <p>`；
  `pve-ci preflight` 只属于 v1 本地流程，在工作站上跑它必然 exit 40（`pvesh-get: command not found`，
  宿主动词只在控制器到宿主的 `pve-ci@host` 强制命令通道里可见），别当环境故障去修。
- `pve-ci status` / `logs` / `vm destroy` / `spare` 的拒绝只在控制器状态目录成立（判据是同时存在
  `ci.db` 与 `logs/server.log`）。工作站上 `status` 会 exit 0 返回本机已退休的 v1 账本（旧项目的 run
  看着像现状），server 模式一律不要用它取状态。
- 凭据时效：会话 12h 到期、空闲 2h 失效（`internal/auth/auth.go`），PAT 默认 90 天。agent/无人值守走
  PAT（`--token` 或 `PVE_CI_TOKEN`）；撞 401 是重新登录或换 PAT，不是服务端坏了。
- `pve-ci login` 必须带 `--cacert <server-ca.pem>`（自签证书），否则 exit 20 报
  `x509: certificate signed by unknown authority`；非交互登录时口令从 stdin 读。
- server 模式几个命令的旗标不一致，照抄会 exit 2：`clusters` / `capacity` / `user list` / `token list`
  输出本身就是 JSON，**不接受** `--json`；`run logs` / `run artifacts` 是流式字节，`--json` 明确拒绝。
  `project` 没有 `list` 子命令，项目 id 要么问人，要么从既有 verdict 的 archive 路径读。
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
