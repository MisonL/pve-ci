# 环境坑

- guest 输出编码不假定 UTF-8：日志按声明编码解码；PS1 必须 UTF-8 BOM。
- QGA exec-status 终态只可读一次；读到 rc=29/PID 不存在 = unknown，不得臆断通过。
- qm guest exec 异步模板禁止 --timeout（qm 直接拒绝）。
- pvesm path 只接受完整 volid（hdd:iso 会报 255）。
- clone 没有 --tags 参数；tags/protection 要在 clone 后 qm set。
- destroy 后 config 消失不代表卷已回收；以卷清单核对为准。
- 别在 Mac 睡眠/断电窗口跑长任务；supervisor 每分钟兜底，但 run 优先。
- 同一步骤集内禁止多步共用同一 logPath：见证头可校验，但正文串味会污染 notContains 断言（引擎无法区分内容归属）。
- guest 路径命名契约分两套谓词，不要混用：
  - `logPath`、`stdoutLog` 与 guest 读路径（file-read/FileReadAll）共用 `internal/guestpath`：只接受
    `C:\ci\` 下规范路径，每段严格 ASCII 白名单 `[A-Za-z0-9._+-]`——`..` 段、空段、段尾 `.`/空格、
    冒号（Win32 备用数据流）、空格、非 ASCII、控制字符以及 `` " ' ; $ & | < > ` * ? [ ] `` 一律拒绝；
    这条路径会作为 `qm guest-exec` 的 argv 元素原样发送，所以比 Windows 文件系统的合法字符集更严。
  - `stage.to`（ISO 内布局，由 `internal/staging` 校验，不经过 guest argv）允许 `C:\ci\` 或 `C:\`
    下的单层文件名，显式拒绝 `: * ? " < > | [ ]` 与段尾 `.`/空格（`[ ]` 在 Windows 合法，但 PowerShell
    按通配符解释会读错文件）；中间带空格或非 ASCII 的 `stage.to` 能上传，但**读它时** guest 读路径谓词
    会拒绝——所以 `stage.to` 也请用白名单字符，别指望转义。冒号在两套谓词里都拒绝。
- products 内容寻址存储的 GC 保留窗 = max(default.json 的 maxCacheAgeHours, 7 天)：若把 ci.json 的缓存窗调得更长，请同步调大 default.json，否则产物可能被 GC 提前回收导致 no_change 失效（不会假绿，只会变慢）。
