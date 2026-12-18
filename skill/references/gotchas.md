# 环境坑

- guest 输出编码不假定 UTF-8：日志按声明编码解码；PS1 必须 UTF-8 BOM。
- QGA exec-status 终态只可读一次；读到 rc=29/PID 不存在 = unknown，不得臆断通过。
- qm guest exec 异步模板禁止 --timeout（qm 直接拒绝）。
- pvesm path 只接受完整 volid（hdd:iso 会报 255）。
- clone 没有 --tags 参数；tags/protection 要在 clone 后 qm set。
- destroy 后 config 消失不代表卷已回收；以卷清单核对为准。
- 别在 Mac 睡眠/断电窗口跑长任务；supervisor 每分钟兜底，但 run 优先。
- 同一步骤集内禁止多步共用同一 logPath：见证头可校验，但正文串味会污染 notContains 断言（引擎无法区分内容归属）。
- guest 路径命名契约：`stage.to`、`logPath`、`stdoutLog` 与 guest 读路径共用同一谓词（`internal/guestpath`），
  只接受 `C:\ci\` 下的规范路径；`..` 段、段尾 `.`/空格、以及 `: * ? " < > | [ ]`、控制字符一律在配置期拒绝
  （`[ ]` 在 Windows 合法，但 PowerShell 按通配符解释会读错文件，契约不支持）。换名，别指望转义。
- products 内容寻址存储的 GC 保留窗 = max(default.json 的 maxCacheAgeHours, 7 天)：若把 ci.json 的缓存窗调得更长，请同步调大 default.json，否则产物可能被 GC 提前回收导致 no_change 失效（不会假绿，只会变慢）。
