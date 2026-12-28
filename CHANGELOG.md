## [Unreleased]

（此处放已完成、尚未发布的改动。发布时改写成 "## [<version>] - YYYY-MM-DD" 并补一句导语。）

### Fixed

- **已退休的 v1 动词不再在工作站上返回陈旧账本**。`refuseV1VerbInServerMode` 的判据此前只有
  「本机 state 目录里同时有 `ci.db` 与 `logs/server.log`」，也就是只有**站在控制器上**才会拒；
  工作站上这些动词照旧读本机那份 v1 残留，还退 0。实测（本机 `~/.local/state/pve-ci/ledger.jsonl`
  留着 12-14 的 v1 run）：`pve-ci status --json` 返回 5 条早已退休的 run 并 exit 0——agent 按旧
  skill 文本拿它做开场检查，就会把十二天前的账本当成生产现状；`pve-ci logs` 报的是
  `archive not found under <本地 state 目录>`，把人往「归档被 GC」上带；`pve-ci vm destroy --vmid 950`
  直接进销毁预览（绕过 server 的归属视图）。现在判据是「本机是 server 宿主 **或** 这台机器接入过
  server」，接入信号取两条：存着会话（`client.json` 里有 server 地址）与环境变量 `PVE_CI_SERVER`
  （agent 侧最常见的配法，凭据文件里根本没有 `client.json`）。四种动词一律 exit 30 并点名替代动词，
  拒绝时不吐 JSON 帧；只读诊断类（`preflight` / `template verify` / `spare status` / `audit`）的
  「本命令不代表 server 队列」提示同口径放宽到工作站。会话文件损坏也按 server 部署处理（失败关闭，
  不让最坏的输入反倒回到旧路径）。**v1 的 `pve-ci run` 也纳进来**：它按本机 config 直连宿主 clone VM，
  在 server 部署上会绕过 server 的归属视图与车道记账（同一台 VM 被两边认领），所以默认 exit 30，
  要真走本地路径得显式加 `--local`——与 `reap --local` 同一个口径，且拒绝发生在读配置之前。
  确实要在这台机器上跑 v1：`pve-ci logout` 清掉会话，server 连不上或会话文件损坏时用
  `pve-ci logout --offline`（只清本地凭据），或 unset
  `PVE_CI_SERVER`——这条退路写进了拒绝消息与 `docs/v1-legacy.md`。
- **runbook 两处按实跑修正**（宿主失联期间在 Kiri 容器里按 `install.md` 逐节执行时发现）：
  §8 卸载的 `systemctl disable --now … pve-ci-route.service` 在没按 §9 装 route unit 的机器上
  会让整条命令 exit 5（`Unit pve-ci-route.service not loaded`；其余四个单元其实已停已禁用，
  但报错会让人怀疑没卸干净）——route 拆成独立一行并按单元文件是否存在来判断（没装过就跳过，真装了就照常报错）；§6 的前置快照 tar
  套 `umask 077`（默认 umask 022 落成 0644，而包里有 TLS 私钥与 `reap-hmac.key`）。
  `deploy/lxc/acceptance-phase1.md` 新增 §8：无宿主验证的逐节结果，以及 §6.2「真机验收待补」
  五行里四行的真实 HTTP 证据（415 `unsupported_media_type`、400 `archive_too_large`、
  403 跨项目 tarSHA、429 + `Retry-After` 与 423 + `Retry-After`）；DB 故障 500 当时未覆盖，12-28 补了
  登录写路径（§9.4）。
- **`deploy/pve-host/selftest.sh` 的 sudoers `env_keep` 检查不再继承 stdin**：wrapper 在执行**任何**
  行式动词前都会先把 stdin 读进参数块（1 MiB 上限）直到 EOF，所以不重定向时交互终端上那句会一直读到
  Ctrl-D（期间敲的每一行都会让它变成 `extra input line` 失败）；把脚本喂给 `bash -s` 更糟——wrapper
  会把还没执行的脚本当 stdin 读走，检查误报 FAIL、后面的用例整段不跑（12-28 在宿主上实跑时撞上）。
  修法是给该调用加 `</dev/null`，并在 `TestPveHostSelftestUsesWrapperConstants` 里按行钉住。同一处守卫
  还加了通则：selftest 里凡把 wrapper 放在**执行位**上的行都必须自带 stdin（管道喂进去或显式
  `</dev/null`）。判据是按引号外的 `;`、`|`、`||`、`&&`、单独的 `&`、`(`、`)`、`{`、`}` 切成简单命令，
  去掉前导控制字与 `sudo`/`runuser`/`env`/`timeout`/`nice`/`ionice`/`stdbuf`/`command` 等前缀命令及其
  选项与数字或带时间单位的位置操作数（`timeout 5`、`timeout 30s`、`timeout 0.5`、`timeout 1m30s` 都算）、`NAME=value` 赋值后，
  首个命令词是 wrapper（`"$HOST"`、`$HOST`、带引号或不带引号的 `${HOST}`、`!"$HOST"`、`$WRAPPER`/
  `$WRAPPER_PATH`，或安装路径
  `…/pve-ci-host`）才算执行——所以
  `sed -n '…' "$HOST"`、`grep -q … "$HOST"`（把 wrapper 当文件读）与 `echo "… (sudo -n $HOST …)"` 这类
  提示文本都不判。已知边界写进函数注释并用表测钉住：引号内的间接执行（`bash -c '… "$HOST" …'`、`sh -c`、
  `eval`）**不判**，运行时生成脚本再执行（`printf … > t.sh; bash t.sh`）同样**不判**，
  前缀命令表没列名的命令也不剥，带修饰的参数展开（`${HOST#x}`）不认，位置操作数只认数字形状（`5`、`0.5`、`30s`、`1m30s`）；
  函数级/循环级重定向、跨行管道会**保守误红**（把重定向写在同一行的同一命令上即可），
  `xargs -I{} "$HOST" {}` 也误红且**避不开**（`{`/`}` 本来就是分隔符，同行加 `</dev/null` 仍判红，
  12-28 实测并已作为用例钉住）；
  表内前缀命令跟选项时不分语义，`command -v "$HOST"` 这类「查路径」也会被读成执行（改用
  `test -x <字面路径>`）。
  只钉那一行挡不住下一个同类调用（注入带引号、不带引号、字面路径三种无 stdin 调用都会红，还原后复验为绿）。

### Added

- **`pve-ci logout --offline`：不联网的登出**。在线 `logout` 先要打到服务端才删本地会话，
  所以控制器失联那天，退休动词拒绝消息给的退路（「先 `pve-ci logout` 清掉保存的会话」）自己就
  走不通——实测在 server 不可达时它 exit 20、`client.json` 原样留着，机器被永久钉在「server
  部署」判定上；会话文件损坏时同样卡死（损坏按 server 部署处理是故意的，但在线 logout 在解析
  那一步就报错）。`--offline` 不做任何网络请求：能解析的会话文件按「本次目标 = 会话所属 server」
  这一条判据处置，目标不同源时保留（跟在线路径同一个理由：删掉别人那次登录的凭据，只会留下一份
  活着却拿不到的会话）；文件损坏或读不出时归属无从确认，仍一并清掉并在消息里写明「无法确认属于
  哪台 server」——那份凭据本来已经不可用（每个读会话的命令都会在同一步失败）。所有分支都明确写
  「未吊销服务端会话」：它仍会活到自己的 TTL。要立刻作废得等 server 恢复可达——本人先 `pve-ci login`（或持 PAT）
  再 `pve-ci passwd`（需当前口令；passwd 在鉴权门之后，会话文件刚删、手里没 PAT 时直接跑会 401），
  或管理员 `user password` / `user disable`（不能停用自己）；改口令与停用都会清掉该账号全部
  会话并吊销其 PAT。`--offline` 不触碰 PAT（吊销 PAT 用 `token revoke`）。消息不回显两个地址做比较——stderr 过全局脱敏，IP 形式的控制器地址会被统一成
  `[REDACTED-IP]:端口`，并排打出来只会读成两台一样的机器。**0.1.3 及之前的 CLI 没有 `--offline`**：
  会是 `flag provided but not defined: -offline` exit 2（发布时若本版定为 0.1.4 可改写成「自 v0.1.4 起」）。

- **降级要能说清坏在哪**：`/healthz`、`/readyz`（以及 `pve-ci info`）在 `degraded:true` 时多带一个
  `degradedReason`——那次让收敛失败的错误（按仓库统一出口口径脱敏、限长 400 rune），`pve-ci watch` 的
  `degraded` finding 也把它写进 detail。此前这个布尔值只说「坏了」：真实事故里（宿主用户态被另一套
  负载的 memcg-OOM 循环加 printk 风暴饿死、sshd 与 pveproxy 不应答、队列停摆两天多），唯一的线索是管理员
  去翻 `audit --server <url>` 的
  `reconcile_failed`——而 `/healthz` 与 `/readyz` 这对无凭据探针（`pve-ci info` 走的就是后者）恰恰是能从
  机器外面直接看到状态的地方。worker 侧的
  原因每轮失败刷新、恢复即清空，健康机器上不会挂着过期原因。

- **事件复盘与验收补录**：`docs/process/2026-12-28-host-wedge-retro.md` 复盘 12-26 的宿主卡死（宿主
  上另一套负载的 `hostsrv.slice` 里一个 `memory.max=0` 的 transient 单元让内核陷入 memcg-OOM 循环、
  printk 风暴饿死宿主用户态；控制器降级 50 小时 31 分），并按实测口径写清 12-28 那次恢复是**宿主重启
  把 CT 带起来后的冷启动补关**（`pve-ci.service` 的 `ExecMainStartTimestamp` 03:02:49Z、`NRestarts=0`，
  而 `mirror_probe` 只在 server 启动时写一次：03:02:50.486Z 的探针与 03:02:52.142Z 的恢复审计相差
  1.656 秒——这段是「探针落库→补关」，「服务启动→补关」约 3.1 秒且起点只有秒级）。同一份复盘也纠正了
  一处易犯的归因：那 26 小时**不是**因为状态面看不见——`/healthz`、`/readyz` 在鉴权门之前返回，
  `pve-ci info` 不需要凭据就能看到 `degraded:true`，是没人在跑；
  `docs/operations.md` §1 据此把「第一步就是无凭据探针」写成明文。`deploy/lxc/acceptance-phase1.md`
  新增 §9：宿主恢复后的生产补验——真 Windows VM 全程 `passed`（`evidence:this-run`、VM 已销毁）、
  `vmbr-ci` 网关与 egress 拦截、`pve-ci-host` wrapper 受限面（selftest 39/39，真实 ssh 一条放行 +
  四条拒答，附可照抄的探针）、DB 写锁 → 登录 500，以及同进程不重启的「降级→自动清降级」两轮实测：
  §9.1 记下注入/撤除的命令形状与打点输出（53 秒 / 63 秒，`MainPID=142` 全程不变；那一块是复评后加固的
  版本，不是 12-28 的逐字原文），并写明「查注入是否生效必须在块内 `ip route del` 之前做」——块体自己会
  撤路由，整块跑完再查必然是空表，会被误读成没注入；并写明四条
  前提——演练窗口内车道必须空闲（本次核对 `runs` 表，最后一个 run 03:06:11Z 已结束）、CT 内不能有走宿主
  那个 IP 的远端挂载（照抄前**在控制器 CT 里**查三条：按地址 `grep -F <pve-host-ip>`——子串匹配、且只认
  源里出现那个 IP 的情形（写成主机名的源要靠类型/形状两条兜，lustre 的 NID 形态未确证不单独依赖）；
  按文件系统类型扫 `mountinfo` 的类型列（含 `smb3`、`fuse.glusterfs`）；按源的形状扫（含 `:` 或 `//`），
  ②③ 给了用合成行自检的命令（CT110 的 mawk 1.3.4 实测输出，并写明三步要在同一层 shell 里连着跑——在宿主
  `mktemp` 出来的文件喂不进 CT 里的 awk；① 只给了 `-F`/`-Fw` 的命中数口径，没配自检命令），
  类型清单在本部署无实例可核、
  `/proc/filesystems` 里那些网络文件系统全没注册，已在文中标注，在宿主上查会假绿）、`audit_log`
  是 append-only 所以演练痕迹删不掉只能登记、收尾不能只靠 `trap`；同时说明注入形态与真事故不同：
  黑洞让 `connect()` 在系统调用层立刻 EINVAL、压根走不到 ssh 的超时，而 12-26 真实卡死从停止写日志到落
  审计实测 **3 分 27 秒**——这个数不能用旗标推算：OpenSSH 的 `ssh_config(5)` 手册页写明 `ConnectTimeout`
  同时覆盖建连与初始
  握手/密钥交换（旗标由 `internal/pvetransport/ssh.go` 用 `-o` 传入，部署里没有 ssh_config 文件参与），`ServerAlive*` 要认证后才生效，
  但这 3 分 27 秒里 ssh 占多久没测过、别拿旗标求和跟它比大小；差额由哪些等待构成未逐段核（08:28:18 是
  最后一条正常日志、不等于 ssh 开始失败的时刻，中间还有 1 分钟一轮的节流）。别拿 53 秒当下限、也别把
  任何旗标和当上限。补齐 8 处缺 `<url>` 的 `audit --server`（`acceptance-phase1.md` 5 处含 §7 表格一行、
  复盘 2 处、本条上方叙述 1 处）——不带值会被 flag 解析直接
  拒掉（CT110 实测打印 usage、exit 2），`docs/operations.md` §1 与 `skill/SKILL.md` 一直是带值形态，那几处
  是旧口径残留，照抄必报错。§8.3 的五项据此改为逐项判定。

### Changed

- **wrapper 里关于 `trap` 的注释按实测改写**：`deploy/pve-host/pve-ci-host` 的 `mirror-put` 段原先写
  「bash 在未处理的 TERM/HUP/INT 下不会跑 EXIT trap，所以显式捕获」，但同一版本的 bash 实测会跑——
  CT110 的 5.2.15（阻塞在 `sleep` 与空转循环两种形态）与宿主的 5.2.37 都在收到 TERM/HUP 时执行了
  EXIT trap（判据是 trap 往标记文件追加的行，不是 129/143 退出码）。显式 `trap 'exit 143' TERM` 仍然
  保留，但理由换成它真正买到的东西：不依赖「致命信号是否触发 EXIT trap」这一版本相关行为、退出码固定、
  且 POSIX 只保证 `exit` 时跑。`internal/pvetransport/scripts_contract_test.go` 的同款说法一并改。
  行为没变，装在宿主上的那份 wrapper 仍是旧注释，下次随升级替换。
- **生产库诊断的降权理由改成最小权限，并撤掉三条写错的机制说法**：规则仍是「打开**生产** `ci.db` 的诊断
  先降权到库属主」（`sudo -u pve-ci sqlite3 -readonly …`，SQL 给全），依据换成「诊断只要读，就不该动用能写
  整个状态目录的身份」。三处被实测推翻：① 「`mode=ro` 在需要恢复 `-shm` 时会直接失败、`-readonly` 不需要」
  ——CT110 的 sqlite 3.40.1 下两种写法都 rc=0 且都会重建 `-shm`，换写法不省风险（只在这台这套 sqlite 上
  测过，未跨版本验证）；② 「root 打开会把 `-shm`/`-wal` 留成 root 属主」——不成立，而且是 sqlite 有意防的
  事：3.40.1 的 `src/os_unix.c` 里有 `robustFchown()`（:558，`return osGeteuid() ? 0 : osFchown(...)`，
  只在 euid 为 0 时动手），`:4678` 把 `-shm`、`:6260` 把 WAL/主库 journal 按主库属主 chown 回去，两处注释
  写的就是这个目的。在 CT110（`sqlite_version()` 回 3.40.1、`dpkg -l sqlite3` 是 `3.40.1-2+deb12u2`）用慢
  stdin 挂住 root 会话（`kill -0` 确认存活）后 `stat`，重建出的 `-shm`/`-wal` 确为 `pve-ci:pve-ci`，与
  实现一致；同目录 root `touch` 与 root 新建的库仍是 `root:root`。那一节现在给的是可整块照抄的命令序列，
  并按 12-28 15:04Z 的重跑逐步核过——原先写成散文时第一步就跑不起来：`d=$(mktemp -d)` 由 root 建出的目录
  是 `700 root:root`，紧接着 `runuser -u pve-ci -- sqlite3` 报 `unable to open database file`，改为
  `d=$(runuser -u pve-ci -- mktemp -d)`。两条更正：先前那句「慢 stdin 一定能把
  会话挂住」我当时并没有验证存活（改成 `kill -0` 才算），而「root 只读打开会重建 `-wal`」也超出实验范围
  （那次只删了 `-shm`，读到的 `-wal` 是上一步留下的），都已删掉；把 dot 命令写错的原因也收窄了——原文
  「3.40.1 对单参数串里的 dot 命令直接报 `near "."`」把面铺大了，CT110 按三种形态重测（`$db` 就是
  `mktemp -d` 下新建的临时库，与 §9.4 现文同口径）：
  `sqlite3 "$db" ".shell echo A" ".shell echo B"` 与 `sqlite3 "$db" ".shell echo S"` 都正常执行（rc=0），
  只有跟在 SQL 后面写成 `sqlite3 "$db" "SELECT 1; .shell sleep 3"` 才报那条错（rc=1），我当初踩的是混写
  那种；本机 macOS 的 sqlite **3.51.0** 上把三种形态也各测一遍
  （12-29），六格表现一致——两个 dot 各占一个参数、整串一条 dot 都执行（rc=0），混写报同一条
  `Error: in prepare` rc=1，所以这是**形态相关、不是版本相关**，别记成版本行为；
  机制层面的解释标为推断、没去核 sqlite 源码。降权规则不变，但依据只剩最小权限：
  `-readonly` 要带是因为它挡写路径，与 `-shm` 属主无关；③ 「仓库其他只读诊断也一律走 `sudo -u pve-ci`」——过头，`restore-drill.sh` 里以 root
  打开的是备份集副本，改为按对象限定。状态目录权限也写正：0700 的属主就是 pve-ci，降权后本来就读得到，
  不是「只有 root 读得到」。
  复盘里宿主 journal 的三组计数改为带 `-k -q` 重测，并说明不加 `-q` 时空结果会打印
  `-- No entries --`、被 `wc -l` 数成 1 行：整个 boot 除最后 102 秒外是 **0 行**，890 万行全落在
  10:59:44 → 11:01:26 这 102 秒里；首次实测（8,050,221）的时刻未记、与后一次相差 856,758 行，原因
  仍未核；所有读数改用 boot id 而非 `-b -1` 定位。告警去重那段按 `cmd/pve-ci/watch_cmd.go` 重写：
  演练不会造成「静音 6 小时」，`--repeat` 只压制同一次持续故障，窗口结束读到 `ok` 后新故障立刻再投。
- **撤掉三处「命令形态」写错的地方**：① §9.1 合成行自检段引的报错原文 `awk: fatal: cannot open file …`
  其实是**宿主 gawk** 的措辞——我那条探针漏了 `pct exec` 前缀，跑在宿主上（12-29 才看出来）；CT110 的 mawk
  实报 `awk: cannot open <路径> (No such file or directory)`。现在两侧原文都给：字节用
  `awk 1 <不存在路径> 2>&1 | cat -A` 看（gawk 裹路径的是**反引号 + 单引号**，即 ``file `<路径>'``，
  mawk 一个都不裹），退出码另用不带管道的 `awk 1 <不存在路径> >/dev/null 2>&1; echo $?` 量——先前那条
  `… 2>&1 | cat -A` 取到的是 `cat` 的码、不是 awk 的，属于「用管道看结果」的老坑；不带管道后宿主 gawk
  5.2.1 与 CT110 mawk 1.3.4 都回 **2**。
  ② §9.4 登录演练写的「在有 tty 的容器 shell 里执行（`pct exec -i 110 -- bash`）」里 **`pct exec` 没有
  `-i` 选项**：宿主实测 `pct exec -i 110 -- true` 报 `400 unable to parse option`、exit 255。真正决定有没有
  tty 的是外层 ssh——**pct 这两个子命令都不自建 pty**、只把外层 stdin 接进去（写法上要把「都」限定在
  `pct enter`/`pct exec`，别顺手把底层 `lxc-attach` 一起断言进去）：非交互 ssh 进去 `tty` 回 `not a tty`；
  单 `-t` 在本地 stdin 不是终端时**根本不分配 pty**（先回 `Pseudo-terminal will not be allocated because
  stdin is not a terminal.`，进去照样 `not a tty`），要脚本化强制分配得写 `-tt`（12-29 三种投法都实测）。
  已改成 `pct exec 110 -- bash` / `pct enter 110` 并写清 tty 来自哪一层。
  ③ §9.4 dot 段的实验记录不可复现：CT110 那三组写成 `sqlite3 db …`（`db` 没定义），macOS 那组只说
  「结果是 2」却没交代库和表。现把建库与收尾写成可照抄的两行
  （`d=$(mktemp -d); db="$d/t.db"; sqlite3 "$db" "CREATE TABLE a(x); INSERT INTO a VALUES(1),(2);"` →
  `rm -f "$db"` + `rmdir "$d"`），macOS 侧改为引用同一口径，`count(*)` 打出的 `2` 因此有出处。本段上面
  那条摘要 bullet 里同样的三组旧写法也一并同步成 `"$db"`（只留这里对旧形态的自指引用），否则发布说明
  自己前后不一致。
- **`nightly` 的时间口径按容器时区写实，并撤掉一个不存在的 systemd 键**：`OnCalendar=*-*-* 02:30:00`
  由容器本地时区解释，生产 CT 是 UTC → 北京 10:30，不是凌晨。原先讲成「低峰期/夜间」的地方
  （`pve-ci-nightly.timer` 注释、`install.md` §4.2、`docs/operations.md`、`nightly.sh` 与 service 的
  头注释）全部改成真实说法；**排程本身没动**（属部署变更，待维护者定）。原注释给的改法里
  「较新的 systemd 支持 `[Timer] Timezone=`」是错的：CT110 是 systemd 252，`systemd-analyze verify` 对带
  该键的 unit 报 `Unknown key 'Timezone' in section [Timer], ignoring.`，照抄后排程静默不变。换成实测可用
  的两种：换算成 UTC 值（`18:30:00` = 北京 02:30），或在表达式尾部写时区（`*-*-* 02:30:00 Asia/Shanghai`——
  systemd 的 NEWS 记 235 起支持带时区的日历表达式，能不能用要以 `systemd-analyze calendar` 在这台机器上
  解析得出来准；CT110 的 252 实测 Next elapse 落在 18:30 UTC）。两种改法都只是**给出的改法**，挪窗口本身
  没在 CT110 上演练过。同三处 unit 指向一并修掉：宿主 vzdump 窗口的落点是
  `install.md` §4 的 `backupWindow` 段而不是 §4.2，并写明那一行只给 v1 preflight 用来「说清窗口」、
  服务端不会替你避让，真要错开得改 `OnCalendar`，并连印着这个时间的文字一起改（`install.md` §4 的
  `systemctl enable` 那行与 §4.2、`docs/operations.md` §1 与 §3、`nightly.sh` 头注释）——`backupWindow`
  记的是宿主 vzdump 窗口，不要把 nightly 的时间写进它；`systemctl enable --now pve-ci-nightly.timer`
  那行在 `install.md` §4「启动与客户端」而不是 §1（原注释写 §1，照 §1 找不到那行）；清单补上
  `internal/config/deploy_test.go` 钉着的 `OnCalendar=*-*-* 02:30:00` 字面断言（漏改会让 `go test` 红）；
  幂等实现改为引用
  `internal/store` 的 `CreateRun`/`ErrIdempotencyConflict` 与 server 侧 runs handler，不再留裸行号、
  也不指向 CHANGELOG。
- **`deploy/pve-host/README.md` 的 selftest 覆盖范围说法修正**：原文写它「断言 `exposure-probe` 在缺
  路由时失败关闭」，但 selftest 里只有一条「网段外 IP 被拒」（`8.8.8.8` 在 `check_ci_ip` 就返回，走不到
  路由判定）；缺路由的失败关闭实际由 `internal/pvetransport/scripts_contract_test.go` 的
  `no-route-fails-closed` 用例（父用例 `TestWrapperExposureProbeFailsClosed`）覆盖。
- **`docs/operations.md` 里夜间回归的投递说法修正**：原文说 nightly 失败「能不能出这台机器取决于
  `PVE_CI_ALERT_CMD`」，但 `OnFailure` → `pve-ci-alert@.service` 只跑 `logger` 写本机 journal，
  `PVE_CI_ALERT_CMD` 是 `pve-ci watch` 自己的投递路径，而 watch 的 findings 里没有 nightly 这一项。
  也就是说夜间回归失败本来就没有出机器的通道——现在按实现写明，可见面是 journal 与 `run list`。
- `deploy/lxc/pve-ci-nightly.timer` 的幂等键注释补上边界：只有「同键 + 请求体逐字节相同」才命中服务端
  重放（键 24 小时过期），非 git 检出退回按日键时，当天源码变过再触发拿到的是 409
  `idempotency_conflict`、`nightly.sh` 直接失败——原注释「重放不会重复排队」会被读成「补投总是无害」。
- `deploy/lxc/install.md` §2.1 的连通性验证命令写明执行身份：那串按控制器上的 root 写（root 读得到
  0600 的 `/var/lib/pve-ci/id_ed25519`），换别的账号要加 `sudo -u pve-ci` 前缀。
- `cmd/pve-ci` 包补了 `TestMain`：把 `HOME` 指到临时目录并清掉 `PVE_CI_SERVER`/`PVE_CI_TOKEN`/
  `PVE_CI_CACERT`/`PVE_CI_STATE_DIR`。上面那条收口顺带暴露出本包多处用例继承了开发机的真实会话
  （日志里能看到 `warning: saved session belongs to …`），同一份测试在 CI 上绿、在有登录态的开发机上红，
  或更糟——静默读到陈旧 ledger 却判成通过。用例仍可自己 `t.Setenv("HOME", …)` 覆盖。

**契约号仍是 3**：`degradedReason` 是探针响应里**新增**的字段，旧客户端读不到也只是没有这条信息，
不影响任何既有调用；退休动词的收口与 `logout --offline` 全在客户端侧（skill 新文案提到
`--offline`，配旧 CLI 时该旗标不存在，会在旗标层 exit 2）。控制器要提供 `degradedReason` 需把服务端升到本版
（纯二进制替换，schema 不变），但工作站侧的收口不必等控制器。

## [0.1.3] - 2026-12-25

一期发布后的第三个补丁版，只做一件对部署有意义的事：**让告警真能出这台机器**。
`pve-ci watch` 从 0.1.1 起就有 `PVE_CI_ALERT_CMD` 这个挂载点，但仓库没有给任何可直接用的投递器，
而 `watch.env.example` 里那句 curl 示例会把带 key 的 webhook URL 放进 argv（`ps` 与 journal 都记得到）——
生产上最可能的通道（企微群机器人）恰好就是这种 URL。本版补上 `pve-ci alert-send`：目标只从 0600 文件读、
认通道 body 里的 errcode、出站正文按本 CLI 既有规则脱敏。另外把 `watch.env.example` 头注释里残留的
`0600` 口径改成与 install.md 一致的 `0640`（就是那次手工验收踩空的同一处矛盾），并加守卫防止再漂。

**契约号仍是 3**：新增的是部署侧动词，skill 不写它，服务端代码一行没动。
控制器要让告警生效需要把 CLI 升到本版（见 install.md §4.1）。

### Added

- `pve-ci alert-send`：第一方的告警投递器，stdin 收 `pve-ci watch` 那帧结论，`--format json` 透传（出站前过脱敏）、
  `--format wecom` 包成企微群机器人的 markdown（正文按 rune 边界截到 4000 字节）。投递目标**只从
  `--url-file` / `PVE_CI_ALERT_URL_FILE` 指的 0600 文件读，没有 `--url` 旗标**——带 key 的 URL 走 argv
  会被 `ps` 与 journal 记到，而 `watch.env.example` 原来那条 curl 示例正是这种写法。它还看通道 body 里的
  `errcode`：HTTP 200 + `errcode!=0` 是「没人收得到」，按 20 退出，不能让 watch 翻去重时间把故障静音。
  该动词**自 v0.1.3 起提供**，install.md §4.1 与 operations.md §1 都写了这条下限——控制器上的 CLI 没升级时
  配 `PVE_CI_ALERT_CMD` 会以「未知动词」失败，等于通道没配。报错只回显 scheme://host，
  **出站正文另过一遍 `archive.Redact`**：`server_unreachable` 的 detail 里带着
  控制器地址，原样投给云上 IM 就是给内网地址开第二条出机器的路。install.md §4.1 给了建文件、接 watch.env
  与不发真故障的演练命令。契约号仍是 3：这个动词由部署侧调用，skill 不写它。
- `docs/usage.md` §4 补一条 v0.1.2 发布后想到的同一处坑：`skill install` 装的是**软链**，所以用
  Source code 归档装完后删掉归档，skill 就又没了。要求把归档解在长期位置，装完立刻
  `pve-ci skill check --dir <落点>` 验一次。

## [0.1.2] - 2026-12-25

一期发布后的第二个补丁版，收的都是「按文档走会在半途拿到假成功」的那类问题：只装发布二进制的
机器上没有 `skill/`，而 `skill install` 此前会建一条指向不存在目录的悬空软链、打印 `installed` 并
退 0；源码快照的 256 MiB 上限和 tar 该排除什么只写在 spec 里，用户文档一句没提。另外把两条
发布后才修的条目从 `[0.1.1]` 段落里挪回本版——那份发布记录当时并不含它们。

**契约号仍是 3**：本版没有服务端行为变更，控制器可以继续跑 0.1.1；换 CLI 不必换服务端。

### Added

- `pve-ci skill install --source <skill 目录>`：不 cd 进仓库也能把已经取到手的 skill 装上，配合
  Release 的 Source code 归档使用。`--source` 指向的目录里没有 `SKILL.md` 就拒绝安装——不能从这扇
  新门再造一次悬空软链。
- `docs/usage.md` 写清源码快照的体积口径：服务端 `maxSourceBytes` 默认 **256 MiB**，
  `snapshot upload` 先问 `GET /v1/limits` 再传，超限在本地就拒（exit 30；绕过 CLI 直传是 413），
  处置是把 `.git` / `node_modules` / 构建产物排除在 tar 外，而不是调大上限。
  `skill/references/gotchas.md` 同步这条，并给出与 `deploy/lxc/nightly.sh` 一致的那组排除项。
- `docs/operations.md` §5 与 `skill/SKILL.md` 写明 `token list` 的读法：行里带 `revokedAt` 的是
  已吊销（该字段只在吊销时出现），在用行里 `lastUsed` 缺失的是从未被使用过的凭据——数「有几枚在用」
  要先把前者剔掉，后者（尤其 admin 角色）没有理由留着。
- `docs/operations.md` §6.10 登记一条二期缺口：**PAT 只能自铸、不能代铸**。服务端 `token create`
  按调用方 subject 建令牌（`internal/server/handlers_admin.go` 的 `createProjectToken`），CLI 没有
  `--user`，而它又要求调用方有 `manage_tokens`。实测：runner 账号自助签发 403
  `manage_tokens required`；管理员代铸的 5 枚 PAT 的 `subject` 全是 `u_admin`。

### Changed

- README 动词表与 `docs/usage.md` §4 明确 **skill 只随仓库分发**、发布二进制不含 `skill/`，并给出
  `git clone` 与 Release Source code 归档两条获取路径。
- 修正 `docs/usage.md` 里 `--json` 被拒的退出码口径（逐条实测）：`info` / `capacity` / `clusters` /
  `user list` / `token list` / `project list` 在旗标解析层就被拒，是 **exit 2**；`run logs` /
  `run artifacts` 有自己的明确拒绝，是 **exit 30**。原文写「2 或 30，取决于走哪条解析路径」，
  把 exit 2 说得像用法之外的信号。
- README 的 verdict 示例补一句口径：`steps` 里有哪些 id 完全由项目那份 `ci.json` 决定。
  示例取的是控制器上 `hello-win` 实际发布的**验收变体**（含 `net-gateway` / `egress-blocked`
  两条网络断言），而仓库自带的 `examples/hello-win/ci.json` 只声明 `run-exe`——照示例去核对
  自己项目的步骤会以为少了两条。builtin 步骤（`pre-checks`）不占 `steps`，结论在 `checks.preChecks`。
  这是第二次接入新项目时实测出来的差异（`hello-win2` 用同一份示例配置跑，`steps` 只有一条）。
- 修正 `docs/usage.md` §2.3 与 `docs/operations.md` §5 里"一人/一 agent 一枚 PAT"的说法：它隐含了
  "能给别人的账号铸令牌"，而一期做不到。现在写清可行的两条路——每 agent 一个账号走会话（实测两个
  账号各自提交，`run get` 的 `actor` 分别是 `u_admin` 与 `u_ci-agent-b`），或接受代铸 PAT 归因到
  管理员；install.md §4.2 同步说明夜间回归用管理员代铸的 runner PAT 时 `actor` 记的是管理员。

### Fixed

- `pve-ci skill where` / `skill install` 找不到仓库 `skill/` 时不再假装成功。此前
  `skillSourceDir()` 回退成相对路径 `"skill"`，install 照着它 `RemoveAll` 目标目录、建一条**悬空
  软链**、打印 `installed …` 并退 0，`where` 也退 0——只有 `skill check` 会露馅。现在 where 与
  install 退 30、check 退 1，三条都把取源码的路径写进报错，install 在定下源目录之前不碰目标目录。
  新增 `TestSkillVerbsFailWithoutRepoCheckout` 与 `TestSkillInstallSourceFlag`；分别摘掉 `where`
  与 `install` 的守卫各跑一次变异，两次都让对应断言变红（第一次变异因缩进没匹配上、实际没改到，
  重做后才是真信号）。
- `install.md` §2 装 `watch.env` 时用 `install -m 0600`（root:root），§4.1 却又教
  `sudo -u pve-ci sh -c '. /etc/pve-ci/watch.env; pve-ci watch'` 做手工验收——这两句互相矛盾：
  systemd 以 root 读 `EnvironmentFile`，单元正常起，但服务用户自己读不到那个文件，验收命令
  直接 `Permission denied`（控制器上实测撞到，文件当时就是 600 root:root）。改成
  `-g pve-ci -m 0640`（该文件按设计不含凭据），带 PAT 的 `nightly.env` 保持 `-o pve-ci -m 0600`，
  并由 `TestWatchEnvInstallGrantsServiceUserRead` 钉住两行的属主与模式。
- `pve-ci audit` 不带 `--server` 时在客户端机器上只剩一句
  `read journal: SSHAudit: ssh ssh-audit failed: exit status 127`（v3 部署没在工作站开放到宿主的
  SSH 通道，这条失败是常态）。只报失败不报出路，容易被读成"环境坏了"去装包或改 SSH；现在补一行
  点名 `pve-ci audit --server <url> [--project <p>] --json`（退出码仍是 20，语义不变）。
  实测工作站复现 + 新提示；`TestAuditLocalFailureHintNamesServerFlag` 钉住措辞。

## [0.1.1] - 2026-12-25

一期发布后的小版本，补的都是"文档说能用、实际链路断在某一步"的那类问题：runner 此前没有任何
官方入口取到自己必须提交的 `--config-sha`（新增 `config list` 并把该读接口的门禁放宽到
`read_run`）；v3 没有可装的第一方定时回归资产（新增 `pve-ci-nightly.timer` + `nightly.sh`）；
告警通道没配时部署验收挡不住（`watch --require-channel`）。另外发布产物从本版本起带
SLSA build provenance，只读 Web UI 能看到每条 run 用的是哪份配置。

**契约号 2→3**：新增了 skill 会写的动词，换 CLI 必须同时换 skill（`pve-ci skill check` 会拒配对）。
服务端要升到本版才支持 `config list`——0.1.0 的服务端上 runner 仍然 403。


### Added

- run 摘要（`GET /v1/runs`、`GET /v1/runs/{id}`）带上 `tarSha` 与 `configSha`，只读 Web UI 的
  运行表新增 `config` 列。此前"这条结论是哪份配置跑出来的"在 UI 与 `run get` 里都看不到，
  于是同一个项目两条 run 结论不同时，只能靠 `audit` 或人回忆有没有换过配置。两个 sha 对
  `read_run` 角色不是秘密（`config list` 本来就列 sha），配置原文继续留在 `publish_config` 后面。
  旧服务端不回这两个字段，UI 显示 `-` 而不是整表报错。
- `.github/CODEOWNERS`：标出发布流水线、部署资产、agent skill、服务端授权面这几块的归属。
  它现在只影响 PR 的 reviewer 路由，**不是门禁**——main 的保护规则里
  `require_code_owner_reviews=false`、审批人数 0，把它变硬要先把审批人数设成 >=1，而单人仓库
  那样做会锁死自己（作者不能批准自己的 PR）。这个边界同时写进 CONTRIBUTING，免得下一个人
  以为 owner 批准是必需的。
- 仓库首屏图（GitHub Social preview）的可复现来源：`scripts/social-preview.sh` 生成
  `docs/assets/social-preview.png`（1280x640，图上命令与耗时取真机验收 run，不是示意值）。
  GitHub 没有开放这个上传的 REST 端点，只能网页传，所以把生成过程放进仓库而不是留一张来历不明的图。
  CONTRIBUTING 补了 `main` 的保护规则（需 PR、需 `test`/`secrets` 通过、禁强推禁删分支、
  管理员保留事故直推的后门），免得贡献者被一个看不见的仓库设置挡住。
- `pve-ci config list --project <p> [--limit N] [--offset M]`：列出已发布 ci.json 的 sha 与时间，
  并把 `GET /v1/projects/{id}/ci-configs` 的门禁从 `publish_config` 放宽到 `read_run`。
  动机是一个会卡死 agent 的断链：`run submit` 强制要 `--config-sha`，而此前唯一的官方取法是
  先 `config publish`——那是 maintainer 动作，runner PAT 必然 403，于是 runner 角色**没有任何入口
  能取到自己必须提交的那个值**，只能靠人把 sha 口头传过去（升级控制器后跑通链路时实测卡在这一步）。
  sha 与发布时间不是敏感物；ci.json **原文**（`env`、内网地址、构建命令都在里面）继续要求
  `publish_config`，所以这条不削弱「agent 改不了断言」的边界。拒绝仍写 `list_configs` 审计行。
  契约号 2→3（新增了 skill 会写的动词，旧构建上没有）。
- 第一方夜间回归资产：`deploy/lxc/nightly.sh` + `pve-ci-nightly.service` + `.timer` +
  `nightly.env.example`。此前 v3 只有备份与巡检两个 timer，"定时跑一轮真回归"这件事在仓库里
  只有 install.md 一句「由外部 cron 触发」，没有可装的东西——而 v1 的 `deploy/scheduler/` 面向
  已退役的本地流程，搬到 server 模式对不上。脚本只走公开动词：tar 源码 → `snapshot upload` →
  `config list` 取生效 sha → `run submit`（幂等键 `nightly-<git sha>`）→ `run wait`，
  退出码即 verdict；不含 `--force`/`--ci-file`，测的就是 agent 走的那同一条路。
  凭据用 runner PAT，写在 0600 的 `/etc/pve-ci/nightly.env` 里，单元不含地址或项目字面量
  （`TestLXCUnitsContract` 对 watch 与 nightly 两个单元同口径禁字面量）。
- `pve-ci watch --require-channel`：部署验收时把「没配投递通道」变成硬失败（退出码 20，
  finding `alert_channel_missing`）。默认不带这个旗标——findings 为空即健康的读法不该被
  「没通道」污染，去重逻辑也会把它当一次持续故障反复投递。但通道没配时告警只进本机 journal，
  真出事那天什么都出不了这台机器，而日志里一路 `ok:true`，所以必须有一个能显式问的入口。
- 发布产物带 SLSA build provenance：`release.yml` 在 `make dist` 之后用
  `actions/attest`（OIDC 换 Sigstore 短期证书）为每份二进制签一份构建溯源，存进仓库的
  attestation API；发布前的回读步骤改成**对从 Release 下载回来的字节**跑
  `gh attestation verify --signer-workflow … --deny-self-hosted-runners`，验不过就不 publish。
  动机是原来那句边界：`SHA256SUMS` 与二进制由同一条流水线产出，能挡下载损坏，挡不住整条 Release
  （含校验文件）被替换。选 attest 而不是 cosign keyless：前者不需要谁生成并保管私钥、不需要往
  Release 里多塞签名文件，使用方用已有的 `gh` 就能验。范围说清：这只证明"谁建的"，不证明
  "构建是密闭的"，也不覆盖 predicate 内容本身的可伪造性——写进 `SECURITY.md`「构建溯源」与
  `docs/operations.md` §6.8，不做过度承诺。`v0.1.0` 的产物没有 attestation，从 `v0.1.1` 起才有。

### Fixed

- `pve-ci skill --help` 此前退 30（走的是"未知子命令"分支），而 `pve-ci --help` 与
  `run --help` 都退 0。问用法不是用错用法：脚本里 `pve-ci skill --help || die` 会把一次帮助查询
  判成失败。现在 `skill -h|--help|help` 打印本动词的用法并退 0，未知子命令仍然退 30。
- `go install github.com/MisonL/pve-ci/cmd/pve-ci@v0.1.1` 装出来的二进制此前自称 `dev (contract 3)`：
  版本号只由 Makefile 经 ldflags 注入，而 `go install` 不经过 Makefile。现在按
  「注入值 > Go 构建信息里的主模块版本 > dev」解析（剥掉 tag 的 `v` 前缀，与发布产物同形），
  本地 `go build` 的 `(devel)` 仍如实报 `dev`，不假装是发布版。README「安装」补上这条路径与
  它的两个差别（不带 commit、不在 Release 校验与 attestation 覆盖范围内）。
- `pve-ci-watch.service` 的目标地址不再写死：`ExecStart` 原来是 `watch --server https://127.0.0.1:8165
  --cacert …`，而 `install.md` §2 教的部署是把 server 的 `addr` 绑成 LXC 自身地址——标准安装上服务完全正常、
  巡检却每 5 分钟报一次 `server_unreachable`（升级 v0.1.0 到控制器时实测撞到，`/readyz` 直连返回
  `{"contract":"2","status":"ready"}` 而 watch 连不上）。单元里去掉全部地址字面量，改由
  `/etc/pve-ci/watch.env` 的 `PVE_CI_SERVER`/`PVE_CI_CACERT` 提供；`--backups` 用 CLI 默认值
  （就是 §5 的约定路径）。地址与 CA 两项都没设时，`watch` 直接报「没有 server 地址：设 PVE_CI_SERVER」
  并以 20 退出——不再沿用通用客户端那句「先 `pve-ci login`」，因为 `/readyz` 不需要凭据，照那句去给
  定时任务建登录会话既做不到也不该做。`TestLXCUnitsContract` 现在禁止该单元的 `ExecStart` 出现地址字面量。

### Changed

- `docs/usage.md` 把 skill 的安装口径写实：`skill install` 建的是**指向仓库 `skill/` 的软链**，
  默认落 `~/.claude/skills/pve-ci`（`--agent codex` 换目录），要一份源共用就
  `--target-dir ~/.agents/skills/pve-ci`，再从各 harness 目录软链。原文只写"可以直接装 + 跨 harness
  用软链"，没给旗标名，照着敲的人不知道 `--dir` 是 `check` 的旗标而不是 `install` 的
  （`install --dir` 会以 exit 2 拒绝）。冷启动核验：干净 clone → `make build` →
  上面四条命令逐个跑过。
- README 首屏补上四枚徽章（CI / release / license / go 版本，URL 逐条 curl 验过 200）与一段
  **真机 verdict 输出**（取自 2026-12-25 通过的那次 run，含 `egress-blocked` 为何 `exitCode:1`
  却判 `passed` 的说明），满足"能复制粘贴、有一行期望输出"的首屏标准；总行数收在 200 行。
- README 瘦身到 193 行（原先 281 行，超出仓库约定的 200 行上限），把"每次会话都要用的"与
  "只在某类任务里用的"分开：命令表只留 server 模式的动词，v1 那一套连同退休说明搬到新的
  `docs/v1-legacy.md`；`--config-sha` 取第一条、`run list` 对未知项目回空数组、串行 lane 三条
  口径压成 README 的一节，细节指回 `docs/usage.md` 与 `docs/operations.md`。
  搬迁做了旧内容回查：被删的每条口径都能在新位置指到落点，其中「结果不是 `done` 或缺 verdict
  时 `run wait` 按 20 退出」原本只活在 README，补进了 `docs/usage.md` §5。
  `docs/README.md` 的文档地图加了 `v1-legacy.md`，并把"一期没有内置调度器"改成准确的说法
  （服务端内没有；定时回归是随部署装的 systemd timer）。

- 把「runner 读不到 ci.json」这条边界的**代价**写进文档，而不只写它的好处（`docs/usage.md`、
  `skill/SKILL.md` §0.3）。原文只说"既拿得到提交所需的信息，也改不了断言"，读起来像纯收益；
  实际上 runner 在提交前看不到会跑哪些断言、期望值与超时，所以"我以为会过 X"这种判断
  在这条路上无法提前核对，只能在跑完后从 `verdict.steps` / `run events` 反查，或找 maintainer 要配置。
  现在两面都写清，并说明不符时表现为 `test_failed`（exit 10）而不是提交被拒——
  不然 agent 会把它当成缺功能去绕。
- Release 正文的摘要规则收紧（`scripts/release-notes.sh`）：每条变更以前只按「。」断句，遇到
  CHANGELOG 里常见的「标题：详述……」写法会把整段详述当成一句留下（`v0.1.0` 的 Release 页面里
  最长一条 1860 字节）。现在断点取**括号外**最早出现的 `。；：`，取到 `：`/`；` 时丢掉分隔符本身；
  240 字节预算内找不到停顿则**整条保留**，不按字节硬切（中文是三字节 UTF-8，切一半就是乱码）。
  分类标题不再从 `###` 提升为 `##`——那会让 Added/Changed/Fixed 与父节「本版本包含」同级，
  读者的大纲里父节下面是空的。新增 `internal/config/release_notes_test.go` 钉住这些契约，
  含一条跑真实 `CHANGELOG.md` + `VERSION` 的回归（发布当天用的就是这两个文件）。
- 串行 lane 从"残余风险"改写成有数字的容量承诺（`docs/operations.md` §3）：拿生产控制器
  `hello-win` 的 20 次真实 run 算出带宽——完整回归 183–215 s（中位约 194 s，13/20 次）、
  命中结果缓存 8–30 s（6/20 次）、失败或 infra 重试最长 765 s，由此得出上限约 18 个真构建 run/小时，
  并说明 `queueDeadline=30m` 在这个分布下能吸收两轮坏 run、夜间回归那一趟要算进容量。
  此前文档只写"吞吐上限就是一轮回归的时长"，等于把拍板要的数字留给读者自己猜。

## [0.1.0] - 2026-12-24

第一个公开发布版。形态是 v3 一期的 server 模式：`pve-ci server` 单进程 + SQLite 状态库 + 本地账号与
项目角色 + HTTP API + 只读 Web UI，后端是一台 Windows CI 构建机与一台 PVE 宿主；随仓库分发 agent skill。
破坏性变更：无（此前没有对外发布过版本，`0.1.0` 之前只有内部使用）。v1 本地流程（单机账本 + 直连
宿主 SSH）保留可用但已标记退休，见 README 附录；两者不要共用状态目录。
产物：`pve-ci-0.1.0-darwin-amd64`、`-darwin-arm64`、`-linux-amd64`、`-linux-arm64` 与 `SHA256SUMS`；
不提供 Windows 二进制（原因见下）。

### Added

- 发布文档与依赖巡检补齐：`SECURITY.md` 加「受支持版本」表（0.x 预发布不支持安全修复、契约号怎么看）、
  「取产物与校验」（只从 Releases 取、`sha256sum -c SHA256SUMS`、校验失败按供应链事件处理而不是"先装上试试"），
  并写明 `PVE_CI_ALERT_CMD` 是一条以 `pve-ci` 身份执行的命令——它属于运维配置而不是用户输入，
  因此 `watch.env` 必须 0600 且不要往里塞带凭据的 URL。`.github/dependabot.yml` 增加 `gom` 生态
  （原先只有 github-actions），Go 依赖更新至少有可见性。

- 面向发布的使用与运维文档：`docs/usage.md`（角色矩阵与两层角色的关系、新项目接入的七步含每步判据、
  日常命令、agent 零旗标接入与四条开场检查、退出码表、现场保留的门禁）、`docs/operations.md`
  （每天看什么、备份的判据不是"任务退出码 0"、串行 lane 的吞吐含义、版本与契约、凭据轮换与
  org 管理员丢失的离线路径、残余风险清单）。`deploy/lxc/acceptance-phase1.md` 新增 §7 残余风险表
  （单控制器、串行 lane、无调度器、构建机 `lan` + 防火墙关闭、隔离依赖宿主规则、自签 TLS 无吊销、
  告警链路自身没监控、审计不回填、v1 账本与 `ci.db` 两套时点、无 Windows 客户端），
  每条写现状/补偿措施/什么时候必须重新评审。

- 生产告警的生产者：`pve-ci watch`（`deploy/lxc/pve-ci-watch.timer` 每 5 分钟跑）。一期部署里唯一会
  自动报出来的东西是 systemd 的 `OnFailure=`（单元失败记一行 journal），`/readyz` 的 `degraded` 和
  「今晚的备份到底成没成」都没人看——install.md 当时也明说 LXC 没有告警通道。`watch` 把这两件事变成
  一次带退出码的巡检：`degraded`/`not_ready`/`server_unreachable`/`backup_missing`/`backup_stale` 是
  `fail`（退出码 20），契约号不一致只是 `warn`（升级期两端不同代是正常状态，不该变成告警风暴）。
  输出是一份 JSON（含 `backupAgeSeconds`），异常时按 `PVE_CI_ALERT_CMD` 投递同一份载荷到 stdin，
  沿用 v1 `watch-alerts.sh` 的投递约定；去重记在状态文件里，持续故障默认每 6 小时重投一次
  （`--repeat 0` 每次都投，便于排障），恢复后状态翻回 `ok`，下一次故障立刻再报。命令按空白切分直接
  exec、不经 shell，所以通道里不能用变量展开或管道——`watch.env.example` 把这条写在注释里。
  单元本身不含任何凭据（`/readyz` 免认证），也不 `Wants=pve-ci.service`：巡检不能把停掉的 controller
  拉起来，那正是它要报的故障。测试：`TestWatch*`（12 条，含「健康时 `findings` 必须是空数组而不是
  null」这条由测试先抓到的实现缺陷）、`TestLXCUnitsContract` 与 `TestOnFailureIsInUnitSection` 覆盖新单元。

- 发布链路（此前仓库没有任何对外发布入口：无 tag、无 Release、无产物，`make` 只有 build/test/vet）：
  `make dist` 交叉编译 darwin/amd64、darwin/arm64、linux/amd64、linux/arm64 四份自包含二进制
  （`CGO_ENABLED=0`、`-trimpath`、版本号经 ldflags 注入）并生成 `dist/SHA256SUMS`；
  `.github/workflows/release.yml` 在推 `v*` tag 时依次跑测试、通用化审计、tag 与 `VERSION` 一致性核对、
  构建、本地校验和、生成 Release Notes，**先建 draft**，再逐份从 Release 回读附件重算校验和，全部对上才
  publish（附件集合与 `dist/` 不一致就停下）。`scripts/release-notes.sh` 从 `CHANGELOG.md` 取该版本段落，
  段落缺失即退出 1——宁可发布失败，也不发一个没有变更说明的 Release。
  issue 模板（bug 报告要复现/期望/实际/退出码/影响范围，功能请求要场景/不做什么/验收判据）、
  PR 模板（验证清单含逐项退出码）与 `.github/ISSUE_TEMPLATE/config.yml`（安全漏洞走私密渠道）一并补上。
  一期**不出 Windows 二进制**：`internal/lock`、`internal/source`、`internal/pipeline` 的状态锁用 POSIX
  `syscall.Flock`，Windows 没有该符号（交叉编译直接失败），控制机按 README 前置是 macOS/Linux。

- 成员/身份/口令的入口（一期只有 HTTP 路由，没有 CLI，也没有 UI 落点）：`pve-ci project member list|add|remove`
  （按动词收旗标，`list` 带 `--role` 属用法错误）、`pve-ci whoami`（当前凭据身份与 PAT 作用域——审计只记
  actor、不记 token id，共用凭据时必须能自己问出「我是谁、scoped 到哪个项目」）、`pve-ci passwd`
  （自助轮换口令）。配套的 `POST /v1/me/password` 是新路由：此前只有管理员能改口令，被邀请的账号
  永远换不掉初始口令。它先校验当前口令（已认证的会话证明的是凭据、不是本人意愿），再复用
  `ChangePasswordTx` 原子吊销该账号的全部会话与 PAT；CLI 把服务端 JSON 发到 stdout、把「旧凭据已失效」
  的处置提示发到 stderr，绝不回显口令。测试：`TestProjectMemberVerbs`、
  `TestProjectMemberAddSendsUserIDAndRole`、`TestSelfPasswordChangeRotatesAndRevokesOldCredentials`、
  `TestWhoAmIVerb`、`TestPasswdVerbSendsCurrentAndNew`。

- 发布前补齐的客户端入口与服务端可见信息：
  `pve-ci run list --project <p> --limit N --offset M`（服务端 `GET /v1/runs` 此前只有 limit，
  默认 50 条以外的事件无法通过任何官方入口取回；分页排序定为 `created_at DESC, rowid DESC`，
  同一时间戳的 run 也有稳定次序）、`pve-ci token list --all`（走已有但无人可达的
  `GET /v1/admin/tokens`，org 管理员能清点全组织 PAT）、`pve-ci token create --out <文件>`
  （明文 PAT 以 0600 + O_EXCL 落文件、stdout 只留 `id=`；不带 `--out` 时保留原行为但补一条 stderr 提示。
  真实诱因：本机签发首枚 runner PAT 时明文进了 transcript，当场吊销重铸）、
  `pve-ci info`（`GET /readyz` 的 CLI 入口）。`/healthz` 与 `/readyz` 现在回 `version` 与 `contract`，
  接入方能在提交任何 run 之前判断客户端与服务端是否同代；契约号不一致时 `info` 只在 stderr 告警、
  不改退出码。测试：`TestListRunsPageOffsetsAreDeterministic`、`TestListRunsOffsetPaging`、
  `TestRunListSendsOffset`、`TestTokenListAllCallsAdminEndpoint`、`TestServerInfoReportsContractMismatch`、
  `TestTokenCreateOutFileKeepsSecretOffStdout`、`TestTokenCreateWarnsWhenPrintingSecret`。
  同期核查后**不加** `run artifacts --index`：服务端 `getArtifact` 只服务 index 1（每份 run 一份归档），
  一个只有合法取值的旗标是假完备，路由的 `{n}` 留给真正的多附件阶段。

- agent 接入缺的两件：`pve-ci project list`（走已有的 `GET /v1/projects`，非 org 管理员只回自己参与的
  项目）与 `PVE_CI_CACERT` 环境变量（显式 `--cacert` 优先）。此前项目 id 只能靠人口述——
  `run list --project <打错的名字>` 返回空数组且 exit 0（服务端 ListRuns 不校验项目存在），agent 会把
  「名字打错」读成「通道空闲」；CA 也只能每条命令补 `--cacert`，漏了只报 x509，看起来像服务端故障。
  测试：`TestProjectListVerb`、`TestProjectListPropagatesServerError`、`TestClientConfigCacertEnv`。

- 账号与运维的 CLI 入口（一期缺口：只有 HTTP 路由，运维只能按 install.md 直连数据库）：
  `pve-ci user list|disable|enable|password`、`pve-ci clusters`、`pve-ci capacity`、`pve-ci logout`、
  `pve-ci reap --server <url>`、`pve-ci audit --server <url> [--project <p>]`、`pve-ci run list --limit N`。
  服务端配套新增 `GET /v1/admin/users`（列表查询不带 `password_hash`）、
  `POST /v1/admin/users/{id}/enable`（`disable` 此前是单向门：停用账号连口令都改不了，409 user_disabled）、
  `GET /v1/limits`（认证后可读的上传上限，供客户端预校验）。
- pve-ci v3 一期（server 模式）：SQLite 状态库（WAL）、本地账号/会话/PAT、项目角色与 CSRF，
  HTTP API（快照上传、run 提交/幂等重放/取消/等待、事件/日志/归档、项目/成员/配置/令牌/审计），
  内嵌只读 UI。
- 服务端 worker：单写者租约、服务端 pre_key 合并、vmid 预留与释放、构建基础设施失败重试预算、
  取消桥接（`cancel_requested` → 运行上下文取消 → pipeline 保证 teardown）、崩溃恢复
  （租约过期后接管或放弃）与只认 HMAC+vmid 标记的 Reap。
- Windows CI 构建后端：源码 tar 上传、远端 sha 校验、`build.sh` 执行、产物 manifest 校验与清理；
  ISO stage 文件改从构建产物目录组装。
- 安全与可运维性：脱敏统一在写库/归档/镜像/`/events`/`/logs` 出口执行；语义化失败分类
  （`build_failed`/`build_infra_failed`/`queue_refused`/`config_invalid`/`internal`）；
  归档 GC（失败归档按天保留、水位下只回收非 steps 文件）与 50MiB/5 份/14 天日志轮转；
  `pve-ci server migrate`、LXC systemd 单元、SQLite 一致性备份、TLS 自签脚本与部署/恢复 runbook。
- 开源收口：Apache-2.0、`SECURITY.md`、`CONTRIBUTING.md`、通用化审计脚本（禁止内网网段/路径/公司数据）、
  CI（gofmt/vet/test/audit/gitleaks）与示例项目说明。

- （历史）pve-ci v1：PVE 一次性 Windows VM 回归流水线。
- 调度资产（`deploy/scheduler/`）：nightly/reap 触发链、`ssh-agent.sh`（无 tty 时用口令文件载入 SSH key）、
  `watch-alerts.sh` 告警投递、cron 与 launchd 模板；Orca automations 作为可选适配器（`deploy/adapters/orca.md`）。
- 示例项目 `examples/hello-win`：Windows 专属的十几行 Go 程序（`RtlGetVersion` 读真实内核版本），
  构建产物由 `peSubsystem` 守卫确认为 PE32+ 控制台程序，再进 guest 执行并断言输出。
- server 模式新增 `pve-ci run list --project <p>` 与 `pve-ci run get --run-id <id>`（此前 CLI 只能
  提交/等待/看日志，管理员看不到队列与历史），README 补 server 模式命令、退出码表与只读 Web UI 入口。
- 源码快照回收：`sources/<tarSHA>.tar` 无任何项目引用且超过 7 天后由 GC 删除（引用计数跨项目），
  删项目会顺带回收它遗留的孤儿文件；回收失败只记日志与审计，不影响删除结果。

### Changed

- 契约号 `1` → `2`（`internal/version.ContractVersion` 与 skill 的 `skill_contract_version`）。
  理由不是协议变了——HTTP 侧只做了加法（`/readyz` 多两个字段、`GET /v1/runs` 多一个 `offset`），
  旧客户端打新服务端仍然可用；理由是 **skill 手册开始写旧构建上不存在的旗标与动词**
  （`info` / `watch` / `project member` / `whoami` / `passwd` / `run list --offset` /
  `token create --out` / `token list --all`）。让 agent 拿新手册去撞 `flag provided but not defined`
  正是这个位要挡的事：不匹配时 `pve-ci skill check` 直接拒绝配对。
  `internal/version/version_test.go` 里硬编码的 contract 值按设计要随 bump 手改——那是有意的
  「改一次要 conscious」门禁。生产控制器若还在跑旧二进制，`info`/`watch` 读不到 `contract` 字段，
  不会误报不一致（见 §5 的说明），升级控制器后自然对齐。
- README 快速开始改成 server 模式优先：先「连到现有 server」（login → `info` / `project list` /
  `capacity` / 提交一轮），再「从零部署」指向 install.md；v1 本地流程整段移到文末附录并写明已退休。
  此前第一屏教的是 `preflight --ci-file` + `run --ci-file`，而工作站上这两条在 v3 部署里必然失败
  （preflight exit 40），新读者照抄第一步就撞墙。新增「安装」一节说明 Release 产物、校验和与
  为什么没有 Windows 二进制。
- 修正 skill/README 里把 `pve-ci clusters` 当 agent 开场检查的说法：`GET /v1/clusters` 是 org 管理员
  专用（清单含节点地址，`internal/server/handlers_runs.go:589`），runner PAT 跑它必然
  403 `org admin required`。凭据自检改用 `pve-ci capacity`（项目角色可见）。`TestSkillOpeningProtocolMatchesV3ServerMode`
  原来把 "pve-ci clusters" 写成必需项——守卫在固定一个错的口径，现在改成：开场检查必须含 `info`，
  且任何提到 `clusters` 的行都要写明需要 org 管理员。gotchas 同时补了「runner PAT 一定撞 403 的清单」
  与「旧 server 的 /readyz 没有 version/contract 字段，不等于契约不一致」。顺带修掉
  `listClusters` 上那句「与 capacity 同口径只对组织管理员开放」的注释——capacity 对项目角色可见，
  正是 runner 自检该用的那条；留着会把下一个人引回同一个 403。

- `Store.ListRuns` 的排序从 `created_at DESC` 改成 `created_at DESC, rowid DESC`：同一秒内提交的 run
  次序原本不确定，加了 `OFFSET` 翻页后同一条记录可能在两页里都出现或都不出现。分层语义要分清：
  store 层 `limit <= 0` 表示「不限条数」，HTTP 层则把省略的 `limit` 落到默认 50、并拒绝 1..200 以外的值
  （`internal/server/handlers_runs.go` 的 `runsDefaultLimit` / `runsMaxLimit`），所以 CLI 不传 `--limit`
  时拿到的是 50 条而不是全表。

- skill 与 README 补齐 agent 侧的凭据口径：runner PAT 的权限边界（实测 403 `publish_config required` /
  `org admin required`，即 agent 能提交/等待/读日志/取消自己的 run，但不能发 ci.json、不能管账号）、
  `--config-sha` 取 `config publish` 输出的第一个 sha（服务端记录号，不是括号里的文件哈希）、
  本机 agent 用 0600 环境文件注入 `PVE_CI_SERVER` / `PVE_CI_TOKEN` / `PVE_CI_CACERT`（只 source、
  不回显，不把 token 写进命令行参数），以及跨 harness 的 skill 布局（源在 `~/.agents/skills/pve-ci`，
  各 harness 目录软链过去，`skill check --dir` 验证）。
- agent skill 与 README 按 v3 server 一期实现收口（文档口径与实现不一致，实测复现）：
  `skill/SKILL.md` 开场协议原先写「任何操作前先跑 `preflight`」，但 v3 生产把宿主动词只开在控制器到
  宿主的 `pve-ci@host` 强制命令通道上，工作站跑 preflight 必然 exit 40 并报
  `pvesh-get: command not found`，而 `references/preflight.md` 的处置动作会把 agent 引向查 SSH 别名、
  keyrefresh、查存储——等于让 agent 去动宿主。现在 §0 按模式分流：server 模式开场用
  `clusters` / `capacity` / `run list --project <p>`，preflight 标注为 v1 专用并说明该 exit 40 属预期；
  同时改掉「server 模式下 `status` 会直接拒绝」的说法——拒绝只在控制器状态目录（`ci.db` +
  `logs/server.log`）成立，工作站上 `status` 是 exit 0 返回陈旧的本机 v1 账本，agent 会把它当现状。
  新增凭据口径：`login` 必须带 `--cacert`（自签证书，否则 exit 20 `x509: unknown authority`）、
  会话 12h/空闲 2h、agent 与无人值守应改用 runner PAT（`token create` + `--token`/`PVE_CI_TOKEN`）；
  §4 路由表补上 server 模式的 `config publish` → `snapshot upload` → `run submit` → `run wait` 链路，
  `references/gotchas.md` 与 `references/errors.md` 同步（含 `capacity`/`clusters`/`user list`/
  `token list` 不接受 `--json`、server 4xx→exit 30 等旗标与错误码口径），README 的 v1 快速开始、
  `preflight`/`status` 行与 server 模式示例同步修正。新增 `TestSkillOpeningProtocolMatchesV3ServerMode`
  钉住这些口径，防再漂回 v1。
- CI 测试网络拓扑进仓库（P1-B/P2-1）：新增 `deploy/network/`——PVE 宿主的 `vmbr-ci.interfaces`
  片段、网关 CT 的 `nftables.conf`（`forward` 默认 drop，只放行控制器/PVE 宿主 → 测试网 + 回包，
  `eth0` 上 masquerade）、`dnsmasq-pve-ci.conf`（`interface=eth1` + `bind-interfaces`，DHCP/DNS 只在
  测试口）、`99-pve-ci.conf`（`ip_forward`），以及控制器上的 `pve-ci-route.service`（到测试网的
  静态路由）；全部用 RFC 5737 占位地址，install.md 新增 §9 给拓扑、安装顺序与验证命令。此前
  这套默认拒绝的转发规则、网关 CT 配置和路由只存在于生产机和文档口述里，公开仓库中无从审阅、
  重建环境也靠记忆重敲；契约测试钉住关键指令并禁止私有网段回到仓库。
- 恢复演练脚本抽成 `deploy/lxc/restore-drill.sh`（P2-2）：install.md 只留指针与判读，脚本正文
  唯一出处由 `deploy_test.go` 固定（可执行位、`bash -n`、依赖检查、`umask 077`、明文整包即删、
  先校验后停服务、失败自动回滚、加密集分支）。此前 install.md 代码块里一份、真机演练另一份，
  文档那份没有测试看过，真机演练跑的是旧脚本。
- 备份集记录 HMAC key 指纹并对账（P3-11）：`backup.sh` 把 `sha256(reap-hmac.key)` 写进备份集
  `hmacFingerprint`（0600），`restore-drill.sh` 拿 `server migrate` 打印的 `hmacFingerprint=` 自动
  比对、不一致直接中止（服务仍在跑）；旧备份集缺该文件时告警并给出手工对账方法。
- 备份保留天数动手前校验（P3-1）：`PVE_CI_BACKUP_RETAIN_DAYS` 非正整数（`abc`/`0`/`-5`/`30d`）在
  任何写入前报错退出——此前 `abc` 会在新备份集已就位后让 `find -mtime +-1` 报错退出，`0` 会
  把全部备份集删光。
- systemd 单元补加固（P3-5）：`pve-ci.service` 加空 `CapabilityBoundingSet=`（8165 不是特权端口）、
  `RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK`、`ProtectKernelTunables/Modules`
  /`ControlGroups`、`RestrictNamespaces`、`RestrictRealtime`、`RestrictSUIDSGID`、
  `SystemCallArchitectures=native`、`LockPersonality`、`UMask=0077`；`pve-ci-backup.service` 加
  `ProtectSystem=strict`、`ProtectHome=yes`、`ReadWritePaths=/var/lib/pve-ci /var/backups/pve-ci`
  （WAL `-shm` 需要可写）、`CapabilityBoundingSet=`、`UMask=0077`、`LockPersonality`。
- 调度资产标注 v1-only 并修掉吞错（P3-7）：`crontab.example` 头部写明这是 v1 单机流程，v3 server
  模式不得照抄 cron reap；`ssh-agent.sh` 载入失败时说明原因、停 agent 并返回非零，
  `nightly.sh`/`reap.sh` 失败即退出；`deploy/adapters/orca.md` 触发日 `2-6` 改 `0-4`（与 cron/launchd
  同义：cron 0=周日）；reap「重试」的注释改成与实现一致（不重试，等下一整点）。
- `config.example.json` 的 `backupWindow` 留空并在 install.md 写明语义（P3-6）：它是**宿主 vzdump
  窗口**（`preflight` 据此判不就绪），不是 pve-ci 自己的备份计划，与 03:30 的 `pve-ci-backup.timer`
  无关；只被 v1 preflight 读取，server 模式不消费。
- install.md 升级 runbook 补全（P3-3）：升级前排空看 `run list`（`status` 是 v1 动词，`capacity` 是 server 模式动词）、
  LXC 快照或整目录+`/etc/pve-ci` 备份（裸 `ci-premigrate-*.db` 不含私钥/HMAC key，回滚起不来）、
  旧二进制留存 `pve-ci.prev`、`server migrate` 带 `PVE_CI_STATE_DIR` 以 `pve-ci` 身份跑；§0 补
  `MIRROR_ROOT` 与 ISO 存储挂载点绑定及各侧预建目录（P3-9）；`openssh-client` 用途更正为接通
  控制器到宿主/构建机（备份与恢复不做远端复制，P3-10）。
- `supervisor install` 嵌入 launchd 模板（P3-12）：新增 `deploy/embed.go`（`go:embed`），二进制装在
  `/usr/local/bin` 不在仓库内时也能取到模板；磁盘上的 `deploy/` 目录仍优先于内嵌副本。
- 宿主自检脚本不再抄死部署常量（P3-4）：`deploy/pve-host/selftest.sh` 从已安装的
  `/usr/local/sbin/pve-ci-host` 现读 `TEMPLATE_VMID`/`ISO_STORAGE`/`MIRROR_ROOT`，`[vmid]` 参数
  真正被使用并校验落在 900-999，并新增一条走 `sudoers` 的用例（`runuser -u pve-ci -- env
  SSH_ORIGINAL_COMMAND=qm-list sudo -n pve-ci-host`）验证 `env_keep SSH_ORIGINAL_COMMAND` 生效——
  此前直接调 wrapper 绕开了这一环，env_keep 丢了也只有到真机才报 missing verb。
- 模板构建 runbook（P3-8）：新增 `scripts/guestbuild/README.md`——`ci-answer.xml` / provision ISO
  / `pre-sysprep.ps1`（Step 6） / `finalize.ps1`（Step 5） / `fw.ps1` / `wu.ps1` 各自干什么、
  构建步骤、必须替换的占位（`wu.ps1` 的代理 `203.0.113.20:7890`、`finalize.ps1` 的 NTP
  `192.0.2.254`、`fw.ps1` 出站阻断的 `192.0.2.0/24`、`ci-answer.xml` 的镜像索引 4、`CI_PASS`），
  并注明 `hostbuild/*.sh` 用 `hdiutil` 仅 macOS 可跑。

- v1 动词在 v3 server 部署的状态目录里失败关闭（P2-H）：`status`、`logs`、`vm destroy`、
  `spare provision` 直接退 30 并给出替代动词（它们读的本地 ledger 已退休，空列表看起来像
  「没有 run」；销毁类动词还会绕过 server 的归属视图直接动 PVE）；`preflight`、`template verify`、
  `spare status`、`audit` 仍可跑，但会提示结论只代表本机/宿主。提示条件只看 server 部署标记
  （`ci.db` + `logs/server.log`），本地留着旧 ledger 时同样提示。
  `reap`/`audit` 的远程目标必须显式给（`--server`，与 `--local` 互斥）——机器上留着一个 server
  的会话不该让这两个动词突然改打远程。
- CLI 输出与参数收口：`run` 的每个动词只接受自己那组旗标（`run cancel --no-destroy` 退 30，
  不再静默接受）；`run events` 改为缩进 JSON 并带换行；`run logs`/`run artifacts` 带 `--json`
  明确报错（流式字节没有 JSON 形态）；`run artifacts` 在服务端未给摘要时说「未做完整性校验」，
  不再打印 `(sha )`。
- `stage.from`/`stage.to` 的校验口径三处合一（WIN-P2-4/P2-5/P3-11/P3-12，**行为收紧：旧配置
  可能要改名**）：新增叶子包 `internal/prodpath` 持有唯一的「仓库相对产物名」谓词，
  `ciproj`（ci.json 解析/发布）、`staging.AssembleTree` 与 `buildbackend` 的产物名检查都指它。
  此前三份宽窄不一：配置期放行的写法一路走到远端才失败，并被归成可重试的 `infra_failed`
  （确定性配置错误被按预算反复重试，verdict 也指不到 ci.json）。收紧掉的名字：`%`
  （`cmd /c tar.exe …` 会先展开 `%VAR%`，等于让一个文件名去读构建机环境变量）、反斜杠、
  盘符冒号与 ADS、`| < > ? * "`、控制字符、空段、尾随点/空格（Win32 会归一成同一个文件）。
  `stage.from` 指向目录现在在组装期就拒（远端产物检查同时加 `-PathType Leaf`），此前它在
  guest 侧让 `Get-FileHash` 抛错。`stage.to` 的两个形状问题移到配置期：含前导/连续空格
  （manifest 用两个空格分隔摘要与路径，guest 侧 `stage-verify.ps1` 按 `-split "  "` 要求恰好
  两段，否则 exit 3 被读成「缺 manifest」），以及只差大小写的碰撞（Windows 上互相覆盖）。
- 服务端契约收口：`POST /v1/runs` 与其余路由同口径拒未知字段（`DisallowUnknownFields`），
  `Idempotency-Key` 限 200 字符（与签发令牌一致）；`/events?after=` 的非整数/负数由静默按 0
  改为 400；`/v1/runs?limit=`（1..200，越界 400）；取消已终态的 run 返回 200 + `noop:true`
  而不是 409（spec：取消是幂等请求，409 会被 CLI 映成 exit 30，看起来像取消失败）。

- ci.json 的 guest 路径接受集收紧（行为收紧，旧配置需改名）：`logPath`/`stdoutLog`、
  `assert.fileExists`/`fileAbsent`/`recordProbe`/`powershell.script` 与 guest 读路径统一为严格
  ASCII 段白名单 `[A-Za-z0-9._+-]`。含非 ASCII、空格、冒号（Win32 备用数据流）或空段的路径
  会在 ci.json 解析时被拒绝（`run submit` / 服务端执行该配置时归类 `config_invalid`，本地 CLI
  为 schema 校验失败），不再等到拉起 VM、跑完步骤后才在 probe 阶段报 infra。宿主 wrapper
  同口径（`selftest.sh` 的 `\n` 统一用 `$'...'`）。
- 端到端在真实 PVE + Windows 模板上跑通：verdict `passed`、teardown 销毁与 ISO 删除均在账本留痕。
- v3 一期真机验收（hello-win）：正向链路、负向矩阵（`test_failed`/`build_failed`/`build_infra_failed`/
  `queue_refused`/`config_invalid`/`cancelled`/journal 注入失败）、崩溃接管、同内容合并与不同内容串行、
  快照路径越界/超限拒绝、跨项目 403 与审计、CSRF/双凭据防护；记录见 `deploy/lxc/acceptance-phase1.md`。
- launchd 任务现在显式渲染工具链 PATH，并在无 tty 的调度会话里
  通过 `ssh-agent.sh` 用口令文件载入密钥；此前最小 PATH 与空 agent 会让 precheck 或 reap 在后台失败。
- verdict 的 `timings.boot`（`qm start` → QGA 就绪）与 `timings.teardown`（`teardown_started` →
  销毁证明，含重试前清理）不再恒为 0。
- v1 JSONL 账本明确**不做轮转**（账本是 View 全量重放的唯一来源，删历史即删事实），
  改为让增长可见：`ledger.Open` 遇到超过 16 MiB 的账本会往 stderr 报一次路径与阈值，
  提示核对写入量与保留策略，而不是原地删行。server 模式不受影响（状态在 SQLite `ci.db`，
  本就不写这个文件）。

### Fixed

- 密钥扫描误报收口：`internal/server/r2srv_test.go` 与 `account_rules_test.go` 的假口令夹具改为
  运行时拼接（不再整段字面量），`.gitleaks.toml` 的 AND allowlist 为历史提交（e149ab8、3317e0e）
  补上对应路径与字面量配对；此前集中推送后 CI 的 secrets job 报 `generic-api-key` 误报，
  修复后全历史扫描 0 命中。
- Round-4 回评收尾：`stepTimeoutSeconds` 拒绝 <1s 的超时（`int(d.Seconds())` 会把 `500ms` 取整成
  0，而 `timeout 0` 反而禁用超时）；限时步骤执行后删掉 `.pve-ci-step-<n>.sh`；`--version` 输出抽到
  `version.DisplayLine` 并补测试；验收记录去掉真实网关 FQDN（改 `<domain>` 占位）、修正 §6.7 引用与
  `preChecksSha` 口径，测试夹具改用通用私网地址；超时诊断结合运行时长——只有实际耗时达到预算才报
  `timed out after <n>s`，步骤自退 124/137 报 `exited with code <n>`。
- 构建步骤超时回归（Round-3 `f60d1c4` 引入，Round-4 真机验收暴露）：`buildScript` 给
  `build[].timeout` 套的 Git Bash 后台 `sleep` 监视器会让 Windows OpenSSH 等到该子进程退出才
  关闭会话，每次限时构建都拖满整段预算（真机：`go build` 533ms 完成后 ssh 仍挂 180s，verdict
  被误判 `build_infra_failed`，3 次 attempt（重试 2 次））。改为前台 coreutils `timeout -k 5 <secs>` 包装
  （限时步骤体写进 `.pve-ci-step-<n>.sh`，heredoc 终止符带步骤体哈希），超时按进程组结束并输出
  `pve-ci: build step <id> timed out after <n>s`；`TestBuildScriptTimeoutKillsHungStep` 实跑验证按时
  终止，脚本契约不再允许后台监视器。
- 产物下载闭合管道竞态（Round-4 真机验收暴露）：`downloadProducts` 在 `extractProducts` 读到 tar
  EOF 后立刻关读端，而 Windows 系统 tar 会把归档补齐到 10KiB 记录边界；写侧写填充字节时拿到
  `io.ErrClosedPipe`，整次构建被误判 `build_infra_failed`（真机 `20261223T181001-hellowin-5632ac75`：
  构建约 2s（timings.build=2）完成却报 closed pipe）。成功路径先 `io.Copy(io.Discard, pr)` 排空余量再关读端；
  `TestDownloadProductsDrainsTrailingTarPadding` 以延迟写填充复现（先红后绿）。
- 第四轮全维度复评（infra 网络 / 控制器宿主备份 / 文档账本 / 测试强度，Claude Code 四路独立评审）：
  - 网关隔离再收口：`nftables.conf` 的 `input` eth1 放行改为 IPv4-only，DNS/ICMP echo 限定目标
    `198.51.100.1`（DHCP udp 67 保留广播）；`forward` 白名单加 `iifname "eth0" oifname "eth1"`（防
    测试网内伪造源地址）；`dnsmasq-pve-ci.conf` 加 `no-hosts`（不把网关 `/etc/hosts` 的名字解析给
    测试网）；`99-pve-ci.conf` 在 eth1 关闭 IPv6 并显式关 IPv6 转发。`vmbr-ci.interfaces` 加
    `post-up sysctl -q -w net.ipv6.conf.vmbr-ci.disable_ipv6=1`：宿主在 vmbr-ci 上不再有 IPv6
    link-local，测试 VM 不能同桥直连宿主 sshd/pveproxy/rpcbind 绕过网关（原先宿主 `[::]:8164`
    与 `accept_ra=1` 就是缺口）。
  - 契约测试不再被注释影子：`TestNetworkAssetsContract` / `TestLXCUnitsContract` 的 musts 只匹配
    「去注释后的指令行」；nftables 的 `input`/`forward` 改为整链精确规则集断言（新增放宽规则或多
    一条就红）；私有网段扫描扩到全仓库（跳过 `.git/dist/node_modules/.superpowers` 与 >1MiB 构建
    产物、沿用 audit 白名单），正则补 3 段/通配/CIDR/IPv6 ULA-link-local/前导零/CGNAT（各段限合法 octet 且有结束边界，
    `10.0.26300` 这类版本号不误报），WalkDir 错误显式报错并在 0 文件时失败。
  - `exposure-probe` 正向对照补到 forward 路径：宿主除路由与网关 ping 外再 `ping <guest>`；
    `scripts/guest/pre-checks.ps1` 只放行 ICMPv4 echo-request（规则名 `pve-ci-icmp-echo`）供这条
    探针使用。wrapper 契约测试桩改为校验 ip/ping/timeout 参数、记录被探测端口并断言 `OPEN` 输出，
    删探测循环/改 ping 目标/删 `-c -W` 都会红。
  - 验收变体契约与判别力：新增 `TestAcceptanceVariantsContract` 读取 `scripts/acceptance/variants/*.json`
    并核对 `egress-blocked.json` 的两个网络断言与 nftables 规则一致；`egress-blocked` 的探测目标从
    TEST-NET-3（`203.0.113.1`，本来就不通，exit 1 分不出「网关丢」与「不可达」）改为管理网可达的
    `223.5.5.5`。
  - 部署资产契约补齐：`tls.sh`（`sh -n` + `umask 077`/chmod/chown/已存在拒绝）、`sudoers.pve-ci`
    三条关键行、`authorized_keys.example`、两份真实 launchd plist 模板（占位符集合与 README 一致
    并能通过 `render-plist.sh` 渲染）、`examples/hello-win/ci.json` 合法解析、wrapper 的
    `CI_GATEWAY`/`CI_NET` 与两侧 route unit 下一跳/`nftables` 白名单交叉一致。
  - 测试强度：`TestBackupAgeMissingBinaryFails` 不再在装有 age 的机器上 skip（隔离 PATH 构造缺
    age 环境）；`restore-drill.sh` 依赖预检补 `sudo`（最小化 Debian 模板没有 sudo 时不再伪装成
    "migrate check failed"）。
  - 文档与账本口径：install.md 升级退化 tar 命令补上 `/etc/pve-ci`、卸载清单补 `pve-ci-route.service`、
    加密备份集描述补 `hmacFingerprint`、`capacity` 改回 server 模式动词、补 `HEALTH_CONNECT_IP`
    （addr 非 127.0.0.1 时必须覆盖）/备份 timer 按容器时区（默认 UTC）/`/readyz` 就绪口径/演练依赖
    含 `sudo` 与 `restore-drill.sh` 安装位置；`deploy/lxc/README.md` 同步网关放行与 IPv6 策略；
    验收记录内悬空引用 `§6.6-2` 改 `§6.4-2`；公开仓库测试夹具里的本地挂载卷绝对路径
    改为通用路径，`scripts/audit-generic.sh` 补 macOS 挂载卷路径规则；CHANGELOG 两处挤在一行的
    多条 bullet 拆回正常列表。
- 网关 CT 隔离补齐（第二轮 R2-INF-4/R2-INF-1 + 第四轮 ICMP 复核）：`deploy/network/gateway/nftables.conf`
  的 `input` 链改为 `policy drop`（此前 `accept`，测试网里被攻破的 VM 可直连网关 CT 的 sshd 等管理
  端口），只放行 `lo`、回包、管理口 `eth0` 整面、测试口 `eth1` 的 DHCP（udp 67）、DNS（udp/tcp 53）
  与 ICMP echo-request（验收变体 `net-gateway` 步骤与 install.md 验证行的「测试 VM ping 网关通」
  依赖它）；`dnsmasq-pve-ci.conf` 加 `no-resolv`（DNS 是网关本机进程不走 `forward` 链，不关上游
  等于给测试网留了到管理网 DNS 的后门）。契约测试 `TestNetworkAssetsContract` 钉住这两条规则与
  2 个 `policy drop`，install.md §9 同步描述。
- 构建机独立凭据的文档补录（P3-10）：`deploy/pve-host/README.md` 与 `deploy/lxc/install.md` §2.1
  写明 `build.windowsCI` 可与宿主分开使用专用文件——`identityFile=/var/lib/pve-ci/id_ed25519_build`、
  `knownHosts=/etc/pve-ci/known_hosts_build`（各自轮换；两者都在备份覆盖范围内）。
- 第三轮全维度复评（server/auth/store/runner/pipeline/buildbackend/CLI）：
  - 认证：绑定项目的 PAT 不能再铸组织级凭据（此前一枚项目 PAT 能换出 org admin token 自己提权，
    spec §12.3）；`Authenticate` 对会话 `TouchSession` 写失败不再塌成 401「未认证」（DB 故障回 500）。
  - 审计脱敏：`audit_log` 的 actor/target 写入前过 `archive.Redact`（登录名可被写成 `Bearer …`、
    target 可带 `user:pass@host`），读出侧对旧行再脱一层兜底（`ListAudit`/`ListAuditForProject`）；
    `audit()` 写失败日志改走脱敏出口 `logf`（target 可能是 submitRun 的 tarSha）。
  - 授权与状态码：`runOrErr` 库读失败回 500（此前一律 404「run 不存在」，把存储故障说成账本丢失）；
    `submitRun` 按 §25.2 在入口校验 tarSha/configSha 为 64 位小写 hex，畸形回 422 `bad_snapshot_ref`
    （不再落成 422 unknown_snapshot_or_config）；`no-destroy`/`keep-on-failure` 延长保留要求
    project admin（§12.2 破坏性操作，新增 `ActionExtendRetention`）；`POST /v1/admin/clusters` 的
    node 过 PVE 节点名语法（拼接进 `pvesh /nodes/<node>` 与宿主 wrapper）；重名用户落进统一 409
    `user_exists`（`ErrDuplicateUser`，同名并发竞态不再 500）；`DELETE …/tokens/{id}` 对已吊销
    令牌幂等 200（重复吊销不再 404）。
  - logout：无会话 cookie（仅 PAT）时回 400 `no_session` 并说明吊销走令牌端点（此前回 204 谎报
    「已退出」而 PAT 仍有效）。
  - runner：`identityInputs` 缺失 `ContentSHA` 直接报错，删掉对 tar 字节另算 sha 的回退——那与
    服务端 pre_key 同源的摘要不是一回事，缓存键会静默错位。
  - 结果缓存：taint 改为带 seq 的 tombstone 并落盘（sidecar `*.taint` 兜底主文件写失败的场景），
    进程重启后未落盘的失败不被旧绿短路成 `no_change`；同 key 成功写入更高 seq 的记录才解除。
  - 重试轮清理证据粘性：某轮 teardown 漏清（`rerr != nil` 或 `Destroyed=false`）后，后续轮次成功
    也不再洗白——终态降 `infra_failed`、`cleanup.destroyed=false`、`nextAction=run-reap`。
  - 构建失败路径的远端目录残渣不再吞：`cleanup` 报错会并进构建错误（`ErrBuildFailed` 的
    `errors.Is` 仍成立），不留「失败 + 残渣」却只报原错误的静默态。
  - CLI：`user add --offline` 的永久失败（重名/角色/口令）退 30（此前一律 20 infra 可重试）；
    `precheck-wrapper` 拒绝位置参数（30）；PAT 认证下的 `logout` 不再发出必然 400 的请求、保留
    本地会话文件并提示用 `token revoke`；删掉 `serverErrorExit` 里对 `ErrForbidden` 的死分支；
    `skill/references/errors.md` 补 exit 30 行并更正 exit 2 描述。
  - 文档：spec §6.1 动词表按一期真实 CLI 面重写（`schedule` 属调度器阶段未实现）、§12.4 cookie
    `Secure` 口径（TLS 直连或 `X-Forwarded-Proto: https`）、§25.4 审计读路径二次脱敏与登录失败。
    限流审计封顶（每 IP 每分钟一行）；`deploy/lxc/install.md` 写明 `--cluster` 须与 `cluster add`
    的 id 一致。
- 第二轮全维度复评（server/auth/store）：
  - 认证：登录速率窗口与账号锁定分开（429 + `Retry-After` / 423 + `Retry-After`，此前混成一个
    `locked`，客户端按锁定退避会白等）；口令错误与存储故障不再一起报 401（DB 故障回 500，
    不把「服务坏了」说成「口令错了」）；停用账号与改密的「会话清理 + 令牌吊销」合进同一事务
    （此前半途中止会留下「人已停用、旧 PAT 仍能用」）。
  - 授权：PAT 签发上限只对 PAT 生效（spec §25.3「不得高于自己当前角色」）——一枚 org viewer PAT
    此前能换出 project admin 凭据；会话签发仍按项目内角色计，org runner 的项目管理员不被误伤。
    maintainer 获得 `read_audit`（§12.2「看本项目审计」）并可查看/吊销**自己**的项目 PAT；
    `capacity` 从「仅组织管理员」改为按可读项目过滤分配行（§12.1 跨项目不可见优先）。两处口径写进 spec。
  - 快照上传契约（spec §25.1）：非 `application/x-tar` 回 415；请求体超限回 413 `snapshot_too_large`、
    tar 结构超限回 400 `archive_too_large`（此前两者都塌成 400，客户端分不清该缩包还是该改上限）；
    存储故障不再被写成 400 `invalid_snapshot`；跨项目引用他人快照以 403 拒绝（此前是 422 unknown）。
    run id 语法收敛到 `schema.runIDRE` 一份出处（slug 段 `{1,64}`、后缀 `{4,8}`），spec §25.2 同步。
  - 审计：签发 PAT 的令牌行与审计行同事务（审计写失败不再留下无主的孤儿令牌）；`audit()` 改用
    `context.WithoutCancel` + 5s 上限并把写失败记进日志（请求取消不再让审计静默丢失）；
    登录失败审计挪到锁外写（一次慢写不再把所有登录串行化）。
  - 请求体：`readJSON` 拒绝尾部多余 JSON 文档（此前只解第一个对象，其余静默丢弃），超限仍报 413；
    `waitRun` 的 `timeout` 非正整数回 400，而不是当成 0 立刻 408。
  - 单写者租约：按分钟刷心跳（TTL 只有 2 分钟，此前启动两分钟后 `leader.json` 就是过期状态，
    接管判定与告警失去依据）；监听失败改为先取消、等 worker 收尾后再以非 0 退（提前返回会在
    teardown 未完成时释放写锁，第二个实例带着半死的 VM 现场接管）；该决策抽出 `supervise` 以便回归。
  - 存储：`DeleteProject` 一并清 `token_issue`（残留行会以已删项目为键占住幂等槽）。
  - `X-Forwarded-Proto: https` 参与 cookie `Secure` 判定（反代终结 TLS 时不再下发可明文传输的会话 cookie）。
  - 文档与代码对齐：spec §20.1 把「请求体超限」写成 422，与 §25.1 的 413 自相矛盾，按实现收敛为
    413（超限）/ 415（媒体类型不对）/ 400（JSON 本身坏）/ 422（领域规则不接受）；§12.2 与 §25.2 同步。


- 第二轮全维度复评（CLI/配置/Web/构建/pipeline/worker/deploy）：
  - CLI 与配置：配置加载失败统一退 30（与 server 同口径）；`--state-dir` 认单横线且缺值/后跟
    旗标时报错；本地动词与 `server`/`server migrate` 拒绝位置参数；`logs` 归档不存在退 30；
    `logout` 只在目标 server 与会话一致且本次未用 PAT 时删本地会话；stdin 上传超限退 30；
    `audit --json` 空发现输出 `[]`；`vm destroy --execute` 与 `reap` 共用调度器门禁；
    client 拒绝非回环明文 http、限制非流式响应体读取时长、`created` 键改小写；
    server 只配 tlsCert/tlsKey 之一直接报错（回环不再静默明文）。
  - Web UI：`startedAt`/`finishedAt` 零值输出 null，预渲染 started 列取 startedAt，页头按
    「每个项目最近 50 条」表述。
  - ci.json 配置期校验：`vm.template>0`；`run.shell ∈ {cmd,ps1}` 且命令非空；`expectedExitCodes`
    非空；`assert.powershell.script` 非空；`logPath`/`stdoutLog` 不得指向 `C:\ci` 根或 harness
    文件；`stage.to` 限可打印 ASCII（PS 5.1 按 ANSI 读 manifest）；assert 嵌套对象（powershell/
    warningCount）未知键报错；vmid 池须落在 900-999。
  - 构建后端：远端进程身份改用 run.pid 记录的进程创建时间（`-EncodedCommand` 命令行不含
    runDir，原命令行核验在真机恒为 MISMATCH）；产物解包改为流式落盘。
  - pipeline/worker：取消与 deadline 分类分开（prepare/构建/步骤各自归因，上下文取消不再开
    新一轮准备，Sleep/QGA 轮询/scsi 等待可被打断）；重试前泄漏 VM 时 `checks.teardown` 不再
    谎报完成（`nextAction=run-reap`）；vmid 分配跳过 PVE 现存 VM（复用本轮回收敛的列表）；
    reconcile 的 CAS 结果不再被外层分配存在性遮蔽；快照提交与回收共用 commit 锁；同内容重传
    刷新 mtime 与 created_at；归档截断不再碰 verdict/attestation；digest 校验与写描述标记合成
    单一宿主动词（`qm-set-digest-description`）；runner 节点状态严格解析。

- 恢复演练脚本全程 `umask 077`（P3-2）：解出的 TLS 私钥、`id_ed25519`、`reap-hmac.key` 不再以默认
  0644 落盘；临时目录 `chmod 711` 是有意的（`pve-ci` 需穿过它跑 migrate 校验，700 会假失败）。
- 越权探测不再无痕（SRV-P2-2）：22 处只回 403 不写审计的分支统一走 `Server.deny`
  （审计 + 403 一起发生，动作名与既有 `add_member`/`publish_config` 同源）。此前「谁在访问
  自己无权访问的项目/令牌/集群/审计接口」在 `audit_log` 里完全看不见，而已经留痕的几处
  说明这本就是设计意图。
- 限流响应可行动（SRV-P3-3）：429 现在带 `Retry-After`（按滑动窗口里最早一条记录出窗的
  剩余秒数，不是谎报整分钟），并按 `action+IP` 每分钟至多一行写审计——匿名流量触发限流
  也要留痕，但不能让限流本身变成灌审计表的入口。
- 令牌视图不再发零值时间戳（SRV-P3-1）：`omitempty` 对 `time.Time` 无效，每枚有效 PAT 都带着
  `"revokedAt":"0001-01-01T00:00:00Z"`，读的人分不清「没吊销」与「公元 1 年吊销」。
- PAT 记录 `last_used`（SRV-P3-2，spec §25.3）：新增幂等的 schema v6 迁移（SQLite 没有
  `ADD COLUMN IF NOT EXISTS`，先查 `pragma_table_info` 再 ALTER），认证成功时按分钟节流写入
  （节流放在 SQL 的 WHERE 里，不做读改写）。轮换密钥时终于能区分「仍在用」与「半年没用」的
  孤儿凭据；记账写失败只记日志，不把在用集成打挂。
- 令牌操作可追责（SRV-P3-5/P3-6/P3-7）：`revoke` 只在确实「找不到」时报 404（存储故障报 404
  会让人以为令牌本就不存在而放弃回收）；审计 target 之外带上 `tokenId`，与 auth 侧的
  `token_created` 能对上；`audit` 现在返回错误，铸凭据/改拓扑这类已发生的副作用写审计失败
  会记服务端日志；`AbortTokenIssue`/`CompleteTokenIssue` 与这些审计改用 `WithoutCancel`，
  客户端在响应到达前断开时不会留下「pending 占位 + 已发出的 PAT」这种审计上看不见的孤儿。
- 集群注册留痕（SRV-P2-1）：`POST /v1/admin/clusters` 是 UPSERT，同 id 换 node 此前静默改完，
  事后答不上「c1 是谁在什么时候挪到另一个节点的」。现在成功也写审计，并记录被替换的节点。
- 删掉 `getLogs` 里永远为假的 `read_logs` 判定（SRV-P3-9）：角色表里每个有 `read_run` 的角色都
  有 `read_logs`，日志的授权实际只有一道门；留着它像是说有第二道。
- Web UI 的 `started` 列改取 `startedAt`（SRV-P3-10）：此前显示的是 `createdAt`，排队中还没开始的
  run 看起来像已经开跑。

- 构建后端不再把远端输出整段吃进内存（WIN-P1-1）：`build.sh` 的 stdout 直接流进 `build.log`，
  内存里只留协议行（`PVECI-<nonce> …`）与有限尾部；stderr 收进 1 MiB 尾部缓冲并标注丢弃量；
  产物 tar 由 `io.Pipe` 流式解包（解包提前返回时先关读端，不挂死写侧 goroutine）。
  一次啰嗦的构建或一份接近上限的产物包，此前都能把控制器内存打满。
- 远端进程与工作目录的清理不再静默（WIN-P2-3/P3-8）：只要没拿到 `DONE`（含 SSH 断开、脚本崩溃，
  不只是超时）就回收构建进程树；`taskkill` 前必须核验该 PID 的命令行仍指向本 run 的工作目录
  （PID 会被复用），核验或 `taskkill` 失败会把原因并进构建错误；`rd /s /q` 之后用
  `Test-Path` 复核，目录仍在就把这次构建判为 infra 失败，而不是留着残渣继续报绿。
- 注入的 `build_unreachable` 故障补上 transient 标记（WIN-P3-7）：此前只有 `ErrBuildInfra`，
  重试预算不覆盖，验收矩阵里的「3 次 attempt」永远走不到。
- `ci.json` 的 `build[].timeout` 现在真的生效（WIN-P2-2）：windows-ci 后端解析了这个字段却
  从不使用，runner 也没把预算传给后端，构建挂死只能等整体 run deadline。现在每一步在
  Git Bash 里带自己的 watchdog（`TERM`，5 秒后 `KILL`），runner 把 Σ `build[].timeout` 作为
  整次构建的传输上限传下去；无法解析或非正的超时值报 `config_invalid`（不重试），
  不再退回「不限」。
- 构建身份不再静默丢工具链指纹（WIN-P3-10）：`identityInputs` 此前吞掉 `EnvFingerprint`
  的错误，探测失败会把 `buildEnv` 落成空串进 `fullKey`/identity/账本 —— 缓存键就此失去
  工具链维度，换了 Go/bash 也算同一身份、命中旧结论。现在探测失败直接上抛，并且一次
  attempt 只探一次（身份阶段探过的指纹随请求传给后端，不再在构建阶段重探）。
- 构建守卫的两个校验改对（WIN-P2-6）：`filesExist`/`shasumCheck` 的越界判定此前用
  `HasPrefix(rel, "..")`，把仓库里合法的 `..foo.exe`、`bin/..secret.dll` 一并误拒；manifest
  行改用 `shasum` 的行格式解析，含空格的文件名不再被当成坏行，二进制标记 `*` 也不再被
  并进文件名。两处都是「产物没问题、守卫先红」。
- staging 失败不再留垃圾（WIN-P3-9）：`AssembleTree` 建出临时树之后的任何一步失败
  （不变量检查、hdiutil/mkisofs）都会把整棵树删掉。此前调用方拿不到 `TempDir`，没人清理，
  每次 infra 重试在 `OutDir` 留一整份源码副本，跑一整晚能把临时盘写满。
- `build[].id` 写进 `build.sh` 前先消毒（WIN-P3-13）：id 此前原样落进 `# step <id>` 注释，
  含换行的 id 等于往受信的构建脚本里注入一行命令，绕开 steps 的超时、日志与断言体系。
- v1 本地 `run` 不再忽略 `buildGuards.root`（WIN-P3-14）：未知值现在报错而不是悄悄走默认分支；
  显式写了 `root` 时提示本地只有一棵树（`repoDir` 既是源码也是产物），远端 worker 才分开两棵 ——
  否则同一份配置本地与远端按不同语义求值，表现为查不到的「本地绿、远端红」。
- 快照登记的 `created_at` 由两条路径共同缺省（SRC-P2-1）：`PutSnapshotChecked`（HTTP 上传走的就是
  这条）不像 `PutSnapshot` 那样给零值补当前时间，登记行落成 0 → `SnapshotFreshRefs` 永远数不到它。
  同一份内容第二次上传时磁盘 mtime 仍是旧的（`ON CONFLICT DO NOTHING` 不改文件），过了保留窗口
  GC 就删掉用户刚上传的 tar，并按 tarSHA 清掉**所有项目**的登记行。
- 源码快照的路径名不再留下 Windows 别名（SRC-P2-2）：`cleanPath` 只剥尾随空格、按「是否以点结尾」
  判断，于是 `x ` 能落盘成 `x`、`CON `/`NUL...` 绕过保留名表。现在按 Win32 的归一规则比较
  （尾随的点与空格都算别名），穿越判定排在别名判定之前（`.. ` 仍报 `path_escape` 而不是普通坏名）。
- 上传被拒都要留痕（SRC-P3-4）：`unsupported_entry` 此前只回 400 不写审计，换个坏名字就能探测
  上传校验边界而不留记录；现在与 `path_escape`/`too_large` 同口径写 `snapshot_upload denied`。
- 证据归档的校验与打包在同一把读锁内完成（SRC-P3-3）：`/artifacts` 此前先 `Verify`（放锁）再遍历
  目录打 tar，两次取锁之间 GC 可以挪走归档或回收非 steps 文件 —— 客户端拿到 500（ENOENT）或一份
  静默缺件的 tar，而账本里 verdict 已封存。新增 `archive.VerifyThen`，读路径改用它。
- identity 阶段的构建机故障按可重试类归因（WRK-P2-1）：工具链指纹探测走 SSH 到构建机，失败此前
  一律归 `infra_failed`（一期重试预算不覆盖），构建机瞬断就是一次即终的失败。现在带
  `build_infra` 标记的探测失败归 `build_infra_failed` 并按预算重试；控制器侧的 identity 错误
  （模板配置、pvesh）仍按 `infra_failed`，不把 PVE API 故障塞进构建重试循环。
- worker 执行路径的存储错误只降级，不再吃掉判定（WRK-P2-2）：attempt 记账、重试期间的取消
  状态读、身份封存三处此前一律 `return err`，而 `RunOnce` 的错误会终止常驻 worker 循环
  （`Run` 直接 return）—— 一个已经跑完并拿到 verdict 的 run 停在 `running`、租约还挂着、
  vmid 预留被 defer 释放而 VM 可能还在，代价只是一条记录没写进去。现在这些都记日志继续收口；
  取消状态读不到时**不再起下一轮**（仍失败关闭），但这一轮的结果照常封存。
- 被接管的 run 不再被当成本实例的故障（WRK-P2-2）：`SealRun` 返回 `sealed=false`（epoch 变了）
  现在带 `worker.ErrTakenOver`，常驻循环按「不是错误」继续收下一单（此前会让队列停摆），
  且**不释放**自己的 vmid 预留——接管方可能正在用它，释放会让第三个 run 拿到同一个号。
- 归档判定重封失败不再是绿的（WRK-P2-3）：`refreshArchiveVerdict` 失败此前只补一个 errorKind，
  status 仍是 passed —— GC 会按 passed 在保留期后回收这份缺证据的归档，结果缓存也记一条
  passed，下次同 fullKey 直接命中一个拿不出证据的「通过」。现在按 spec §20.5 降级为
  `infra_failed`（errorKind `evidence:archive-verdict`），退出码非 0，缓存不写绿。

- 客户端会话串发（CLI-P1-1/P2-3）：`--server` 或 `PVE_CI_SERVER` 指向另一台主机时，
  保存在 `~/.config/pve-ci/client.json` 的会话 cookie/CSRF（以及登录时记下的 CA）不再被发出去，
  并在 stderr 说明如何重新登录；会话文件改为原子写（临时文件 + rename）、目录/文件权限收紧，
  损坏的 JSON 显式报错并提示删除重登，不再静默当成「未登录」。
- 客户端超时（CLI-P2-2）：HTTP transport 补齐连接/TLS 握手/响应头超时（响应头 180s，
  大于服务端 `/wait` 单次最长 120s 挂起），`http.Client.Timeout` 保持 0 以放行长日志与产物流；
  `WaitRun` 的每次请求按总预算裁剪，`--timeout` 真正生效（此前服务端挂住时无限等待）。
- 账号策略只有一个出处（CLI-P2-4/SRV-P3-4）：`auth.CreateUser`/`ChangePassword` 统一要求
  口令 ≥8 字符、账号名非空且 ≤256 字节，HTTP 入口、`user add --offline`（install.md 的首个
  管理员引导命令）与 CLI 都继承同一口径；此前只有在线路径的 handler 校验，离线能建出弱口令账号。
- 取消路径的终态事实不再丢失（WRK-P1-1）：`database/sql` 对已取消的 context 立即返回
  `ctx.Err()`，server 模式下 ctx 被取消（Ctrl-C、整体超时、租约丢失、关停）时 `verdict_final`
  等终态事件写不进 store journal，`cancelled` 会被误降级成 `internal`（exit 50）。事件写入改用
  `context.WithoutCancel`，真正的存储故障仍然降级并报错。
- 审计不再被未认证输入灌库（SRV-P1-1）：登录的限流分支此前排在用户名长度守卫之前，
  4MiB 的用户名会被原样写进永久表 `audit_log.actor` 并作为内存表键长期驻留。长度守卫提到
  `Login` 最前，`AppendAudit` 另对 actor/target 兜底截断到 256 字节（按 UTF-8 边界）。
- 客户端不再把空响应当成功（CLI-P3-9/P3-10）：`login` 拿到空 token、`config publish`/
  `token create`/`user add` 拿到非 JSON 或空字段时返回错误，不再打印 `id=`/`token=`/`(local )` 并退 0。
- 快照上传的超限有明确结论（CLI-P3-7）：上传前读 `GET /v1/limits`，文件超上限时在本地就拒绝；
  stdin 用计数读按上限截停；取不到上限时说明并交给服务端判定，不再把超限拖成半路断开的网络错误。
- 仓库里的 `cmd/pve-ci/skill` 是指向自身的软链（一次 `skill install --target-dir` 误操作的产物，
  解析即 ELOOP），已删除；`skillInstallReplaceable` 的源目录保护由该路径的守卫测试继续覆盖。

- 文档里 v3 快照打包命令与构建后端不一致：`examples/README.md`、`deploy/lxc/install.md`、
  `deploy/lxc/acceptance-phase1.md` §1 都写 `tar -C . -cf /tmp/src.tar examples/hello-win`
  （repo 根 tar），而 `windows-ci` 构建后端直接解到 `src` 并从 tar 根执行 build 步骤、
  不应用 `ci.json` 的 `repoDir`，照文档上传必然 `build_failed`（`go: go.mod file not found`）。
  已改为项目根 tar（`tar -C examples/hello-win -cf /tmp/src.tar .`）并写明 `repoDir`
  只在 v1 本地流程生效（2026-12-22 手工复跑发现，见验收记录 §6.8）。
- reconcile 收口的终态与销毁证据对齐：reap 已写下 destroyed 事件（分配也释放了）时，终态此前仍写 cleanup.destroyed=false——有证据却说没销毁，复制给 follower 的 verdict 也跟着说谎。
- follower 不再在 leader 还在跑时被判 queue_refused：等待上限此前按 follower 自己提交时的队列截止算，leader 正常运行时 follower 先失败。现在 leader 还在推进就继续等，超时结论里带 leader id（spec §13.3）。
- 快照回收的引用补上「保留期内被登记」：刚上传还没提交 run 的快照、以及另一项目仍登记着的共享快照，此前会被回收。登记行的 created_at 改为缺省当前时间（此前恒为 0，看起来都是陈旧登记）。
- worker/reconcile/reap 写的事件不再落成 year 1：`AppendEvent` 直接写 `ev.At`，而这些事件字面量都没填 At，落库时间就是 0001-01-01，事件流里的排序与时间证据全废。没填 At 时改用当前时间。
- 过期 owner 不再改写终态 run 的身份字段：`SealRun` 此前只按 id 匹配，被接管者能把已终态 run 的 pre_key/full_key/env_fingerprint/build_env 改成一次从未发生的构建。现在要求 state='running' 且 epoch 匹配。
- follower 的 verdict 不再带 leader 的 runId：verdict 复制给 follower 时原样带着 leader 的 runId（此前只在 runId 为空时补），读 follower 终态的人会被告知错误的归属，而 runId 是事件/归档/缓存的关联键。现在按行归属。
- 证据出口流式化补提交：`archive.StreamRedact`（按行脱敏、跨行 PEM 整块缓冲）与 `archive.OpenSealed`（流式校验摘要后返回新句柄），供 `/logs` 与 `/artifacts` 大文件路径使用（见上一节）。
- 运维动线修复（deploy/）：`nightly.sh` 先绝对化 `HERE`/`CI_FILE` 再切目录（cron 的 cd 不再被脚本内 `cd $HOME` 覆盖，夜间回归不再"永不运行且 exit 0"）；`reap.sh` 自建日志目录；`backup.sh` 前置检查 `sqlite3/rsync/find`、可写性检查先于 chmod 给出准确原因、INT/TERM 清理后按信号退出、备份集收录 `/etc/pve-ci` 与 `known_hosts`、注释写明 DB/state 的时点语义；`render-plist.sh` + `deploy/scheduler/README.md` 补 launchd 占位符渲染与日志目录说明；`supervisor install` 创建 state/日志目录；`pve-ci-host` 的 `read_line` 接受"末行无换行"的参数；`.gitattributes` 补 sudoers/crontab/authorized_keys/Makefile/审计词表的 `eol=lf`；`audit-generic.sh` 扫描范围改为全部 `git ls-files`（仓库根与 `.github/` 不再盲区）；`.gitleaks.toml` 按"文件+夹具字面量"重写（删失效条目、补真实夹具文件），CONTRIBUTING 口径同步；`ci.yml` 版本门禁改为字段精确比较；`audit` 在 v3 下从 `ci.db` 的 run 生命周期取审计窗口；install.md 补前置条件、`127.0.0.1` 登录示例、恢复演练的 `chmod 711`（pve-ci 身份可穿过临时目录）、卸载与凭据处置；acceptance 文档更正 `run wait` 映码口径。
- server 侧边界再收口（一批 P2/P3）：`/events` 支持 `limit`（默认 1000、上限 5000）并给出 `X-Next-After` 游标（此前无上限、整段事件流一次读进内存下发）；`/logs` 与 `/artifacts` 改为流式（日志两遍：流式校验摘要 + 流式脱敏输出；大文件打包落临时文件脱敏），不再整份读进内存；maintainer 补 `cancel_other`；`ci-configs` 列表分页（limit ≤ 200）；`/clusters` 仅组织管理员；跨项目读 run 与「不存在」同形 404（原来 403/404 会泄露 run id 是否存在）；`writeJSON`/`writeErr` 收敛为方法并记录 Encode 失败；ci.json 首个解码错误脱敏；客户端 HTTP 超时 15 分钟；CSP 与（TLS 下）HSTS；会话 cookie 的 Secure 只在 HTTPS 设置（此前恒 true，HTTP 调试登录必丢 cookie）；`archiveDir` 只认封存归档；`/audit?project=` 允许项目管理员看本项目审计（全局仍组织管理员）；建令牌要求 `Idempotency-Key`，同 key 重放 409（schema v4 `token_issue`，重试不再多铸凭据）；新增 `POST /v1/admin/users/{id}/disable` 与 `/password` 管理入口；wait 轮询 100ms→500ms 且用服务端时钟；删掉无生产调用方的 `auth.Allowed`/`orgAllowed`；`X-Archive-SHA256` 注释与 SECURITY.md 口径对齐。
- 登录与请求体的防护收口：`Login` 的 PBKDF2（600k 轮）移出全局锁（此前整段持 `a.mu`，并发登录串行化、随便几个请求就能把登录打满）；未知/停用账号也走一遍固定诱饵哈希（响应时间不再暴露账号是否存在）；失败锁定按（用户名, IP）计（此前只按用户名，攻击者可锁死任意账号）；脱敏词表补 `passphrase/credentials?/pwd/auth/session_key`；客户端响应读取超过上限时显式报错（此前静默截断、报 "unexpected end of JSON"）；HTTP 请求体超限一律 413（`body_too_large`/`config_too_large`），不再截断后按 "invalid JSON" 报错。
- 第八轮复核（仅 P3）：账本「锚点领先」测试补到「自愈后 Append 从 seq+1 继续」（变异检查）；第二个 Open 的句柄关闭；`audit` 对排队中且无事件的 run 不再造零宽窗口（不冒充已覆盖）；GC 的 rename ENOENT 只在父目录仍在时跳过（状态目录被卸挂会报错而不是静默空转）；`gcLoop` 出错时同时报告已回收数量。
- 第七轮收尾复核（只剩 P3）：「锚点领先→重读」分支补并发窗口测试（测试缝构造两次读取之间追加）；同 seq 摘要不符的错误文案改为「末行被改写」；自愈时同步 `lastSeq`（避免写者 Append 撞 seq）；`audit` 的 `LastEventTimes` 失败显式告警；删除无调用方的 `LastEventAt`；schema v5 增加 `event(run_id, at)` 索引（审计按 run 取最后事件时间）；GC 的 `RemoveAll` 失败仍计入回收项、外部已删的归档按 ENOENT 跳过，rename-aside 有 seam 测试；测试里泄漏的账本句柄已 Close。
- 第六轮复核修复：账本锚点 tmp 改为唯一名（并发写/自愈不再互相截断）、「锚点领先」先重读文件再判定（并发 Append 窗口不再误报）、锚点自愈有内容断言；备份集排除 `ledger.jsonl.head`（运行中备份的时点错位不再让恢复后的账本打不开）；`audit` 的非 done 窗口用一条 `GROUP BY` 取最后事件时间（不再逐 run 扫表）、倒序窗口归一到 start；恢复演练在 `/etc/pve-ci` 复位失败时删除刚建的空目录（避免下次演练误判"已存在"）；`StreamRedact` 对引号未闭合的截断敏感值整段替换；GC 整份删除改为写锁内 rename、锁外 RemoveAll（大归档删除不再阻塞读路径），并清理上次崩溃留下的 `.deleting-*`；`run artifacts` 在服务端未给摘要时显式提示跳过校验。
- 第五轮复核修复：账本链尾锚点改为「锚点落后=良性」（并发读/掉电窗口不再让账本永久打不开），锚点写入补 fsync（tmp+目录）；`audit` 对非 done 的 run 用最后一条事件时间闭窗（`unreachable` 不再塌成零宽、把合法会话全误报），回退账本时显式提示；恢复演练只在 `/etc/pve-ci` 不存在时、校验通过后从备份集复位配置（已存在的机器不覆盖）；`.pinned` 不进 checksums 清单、反向缺件检查也跳过它（pin 后重封不再永久 409）；`StreamRedact` 的分行键值处理覆盖非字符串值、同行后续字段、连续敏感键与结构行；`run artifacts` 下载后与 `X-Archive-SHA256` 比对并删除半份文件，错误体超上限时消息带原因；GC 整份删除归档进写锁；`UpdateSealed` 文档写明 mutate 不可再调加锁函数；render-plist 头注释变量名与模板一致；install.md 备份说明与 known_hosts 来源对齐。
- 两处残余 P3 收口：登录在途尝试计入锁定阈值（并发请求不再放大 maxFailures）；JSONL 账本增加链尾锚点 `<ledger>.head`（最后一条事件被改写或截掉都能被发现；无锚点的旧文件仍可读，锚点写失败时降级为无锚点模式）。
- 归档重封与校验/打包读的竞态：`archive` 增加读写锁，`Seal`/`UpdateSealed`（改 verdict 后重算清单）在写锁内完成、`Verify`/`ReadSealed`/`OpenSealed` 持读锁，压力回收的删除+重写清单也在写锁内。`refreshArchiveVerdict` 改走 `UpdateSealed`，`/artifacts` 不再有毫秒级 409 `integrity_broken` 窗口。
- 第四轮复评续：`ci.json` 的 `stage.to` 在配置加载/发布期就按 ISO 组装同一套规则校验（`C:\ci\` 之外直接拒绝，不再等占 vmid 后以可重试 infra 失败）；`source.cleanPath` 的整条路径上限预留解包前缀（4096→3840）；`audit` 对 `unreachable` 等非 running 的 run 也闭窗（此前窗口永远 open，之后的 root 会话都被算成"已记账"），`ci.db` 未迁移时退回账本，窗口数触顶时显式告警；`skill install --target-dir` 拒绝源目录自身/祖先/子目录（绝对路径比较）；`run wait` 之外，`run logs/artifacts` 的流式改动与 token 幂等 409 文案同步。
- 第四轮复评审出的问题修复：`Verify` 增加「清单列出但磁盘缺失」的反向校验（删掉不利证据此前能通过 artifacts 出口）；`StreamRedact` 只对私钥 BEGIN 行做跨行缓冲、flush 时走完整文本规则（CERTIFICATE/未闭合 BEGIN 不再豁免后续内容的脱敏），并处理 pretty-print JSON「键在上一行、值在下一行」的敏感字段；`TruncateNonAssert` 一轮不够时把非断言证据继续压到 4KiB（不再把本可通过的 run 误判为 evidence_overflow），错误文案与条件一致；压力回收后无条件重写清单（上一轮写失败不会永久陈旧）；`journal` 脱敏往返改用 `json.Number`（>2^53 整数不再被 float64 改值）；`user add --offline` 改用全局 `--state-dir`/`PVE_CI_STATE_DIR`（此前被参数摘除后永远报缺旗标，首个管理员引导命令失效）；`run logs`/`run artifacts` 改为流式输出/落盘（64MiB 上限不再挡住 500MiB 证据）；跨 IP 失败按用户名加递增延迟（不锁定，避免账号被锁死）+ 用户名长度上限；`run events` 空态返回 `[]`；`ci-configs` 支持 `offset` 并在截断时给 `X-Configs-Truncated`；logout cookie 的 Secure 与登录同口径；渲染 launchd 模板的环境变量名与占位符一致（`__NAME__`）、README 变量名与模板对齐；恢复演练把备份集里的 `/etc/pve-ci` 复位（全新容器恢复后服务能启动）；backup.sh 的 known_hosts 取自 `/etc/pve-ci`，不可读时显式告警；crontab 的 reap 行先建日志目录再做重定向；`audit-generic` 跳过已删除的索引项/子模块目录；`supervisor install` 处理 HOME 缺失；`.gitleaks.toml` 补回 `source.go` 的历史夹具并说明 PEM 按类放行的边界；CONTRIBUTING 的 gitleaks 验证改为 `git archive` 导出树 + 历史区间扫描。
- 事件流分页的客户端跟进：`run events` 跟随 `X-Next-After` 拉到最后一页再合并（服务端已按 1000 条分页，只取第一页会让长 run 的事件流缺后半段）；`token_issue` 签发记录顺手清理 30 天前的行，表不随令牌数量无限增长。
- 收尾两处小修：`status --json` 空态输出 `"runs":[]`（此前 null）；`nightly.sh`/`reap.sh` 的 `CDPATH` 赋空写法改为 shellcheck 认可的形式（行为不变）。
- CLI 细节对齐（一批 P3）：`vm destroy` 不带 `--vmid` 打 usage（不再只报 "vmid 0 outside 900-999"）；`preflight --phase` 校验取值闭集；`template verify` 的 Detail 出口脱敏；`--no-destroy` 帮助文案与实际语义一致（等同 `--keep-on-failure`，保留窗口由 ci.json 策略决定）；`run wait --timeout 0/负值` 明确报错（此前静默改成 30s）；`token list` 要求 `--project`；`server migrate` 去掉注册但不读的 `--config`；`supervisor tick/audit` 补 `--config`；`spare status --json` 空态输出 `[]` 而不是 `null`；README 命令表补齐 server 模式命令，`run cancel` 返回码与 `--force` 的 `action` 口径按实现更正（SKILL.md/errors.md 同步）。
- CLI 契约收口（一批）：`--state-dir` 预扫后从参数里摘除（此前只设环境变量，命令带它会被各 FlagSet 当未知旗标退 2）；`logs --json --pin` 输出单帧 JSON（此前是纯文本）；`status --json --reconcile` 合成单帧（此前两段 JSON，第二段被消费者丢掉）；`printJSON` 遇到非 JSON 响应体退 20（此前原样打印并退 0，被当成成功）；`logs --run-id/--pin` 校验 run id（此前直接进 glob，通配符可匹配到别的归档）；`precheck-wrapper` 配置读取失败也写 durable alert（此前只退 1 不给原因）；CLI 错误输出统一走脱敏出口（本地传输错误会带内网地址）；`skill install --target-dir` 只替换不存在/空目录/符号链接/pve-ci skill 目录（此前无条件 `RemoveAll`，指到任意目录会整目录删掉）；`errors.md` 补上 exit 1（包装器/自检不就绪）与 exit 2（命令行解析失败）。`ci.json` 的 `vm.template` 与控制面模板不一致时提交期即拒（HTTP 422 `config_template_mismatch`，此前等到 clone 期才以 `ErrTokenInvalid` 失败），`spare provision` 改用配置里的模板；客户端把项目 id 作为 URL 路径段转义（此前拼接原文，含 `/` 的 id 会改写路由）。
- 源码快照与暂存路径的边界收口：`source.cleanPath` 增加整条路径长度上限（4096，单段 255 的旧规则下深路径会超出下游文件系统限制）；staging 只允许暂存到 `C:\ci\`，驱动根下的任意单段文件名（`C:\bootmgr` 等，等于允许覆盖系统盘根目录）一律拒绝；`work/<runID>` 解包前先清目录（崩溃残片会让 `O_EXCL` 报 EEXIST，同一 run 无法再次解包）并校验 run id 形状。
- 归档证据的三处口径收口：① `TruncateNonAssert` 按截断后的实际大小核算（此前按原大小扣减，截断只留 1/4 的文件被记成 0 字节，实际仍超 cap 也放行，`evidence_overflow` 永不触发）；`truncateFile` 只读要保留的前缀，不再整份读进内存。② 水位压力回收删掉非 steps 文件后重算 `checksums.sha256`（清单还列着已删文件会让 `logs` 把整份证据报成 `evidenceIntegrity=broken`）。③ HTTP `/logs` 与 `/artifacts` 出口与 CLI 同口径校验 checksums（篡改/损坏 → 409 `integrity_broken`），`verdict.archive` 的首段必须是 run 自己的项目（此前只校验形状与 run id 末段，可指向别的项目目录下的同名 run）。删掉从未被调用的 `SelectForDelete`/`KeepOpts`/`Entry`（与线上 GC 策略是两套定义）。
- v1 账本（JSONL）完整性与脱敏：`scan` 流式逐行读取并检查 `sc.Err()`（超长行此前静默截断，`lastSeq` 只到截断点，后续追加复用已存在的 seq）；读路径校验 seq 严格递增（两写者/手工拼接的重复 seq 此前照单全收）；每条新事件带上一行摘要（`prev`），读路径校验哈希链，篡改历史行会被识别（旧文件保持可读，从下一次追加开始接链）；`journal` 的 v1 账本适配器写入前与 v3 同口径脱敏（此前凭据原样落进 JSONL）。
- 状态目录本地残留对 unreachable 的 run 一并回收：`work/<runID>`、`staging-<runID>-*`、`ci-<runID>.iso` 此前只在 run 收敛到 done 后才清，长期收不了口的现场（VM 还在场、缺席证明失败、destroyed 证据写不进）会让状态目录单调增长。unreachable 的 run 已无活着的执行者，本地产物（run 私有临时物）现在同样按保留期规则回收。
- 合并键上的 flags 归一化：`flags_json` 是 `ActiveRunByKey` 的精确匹配键，此前按客户端原始序列化存储，`{}`、`{"force":false}`、`{ "coalesce":true }` 这些语义等价的写法互不相等，本应合并的重复提交不会合并。现在提交入口统一归一化（固定字段序、缺省值展开）；未知键与坏 JSON 直接拒绝（HTTP 422 `bad_flags`），拼错的旗标不再被静默当成没传。
- 取消标志读失败不再当成「未取消」：`cancelRequested` 此前把存储错误吞成 false（fail-open），构建前检查出错照样拉起构建、重试循环里出错照样再跑一轮。现在两条路径都失败关闭（返回错误、run 留在 running 交给租约收敛），`watchCancel` 轮询出错不取消但会记日志，故障恢复后仍正常响应取消。存储侧加 `cancel_check_fail` 故障注入钩子供测试。
- `AttachRun` 拒绝成环挂接：`attached_to` 链数据损坏成环时根遍历此前是死循环（调用方只能等 ctx 超时）；follower 等于 leader 的自我挂接也被接受，run 从此退出队列且无人执行。现在遍历带访问集、成环报错，follower 在 leader 链上（含自挂）直接 `ErrStateConflict`。
- 重复 run/事件与 vmid 占用的冲突判定改看 sqlite 错误码（唯一索引 2067 / 主键 1555），不再对错误文本做 `UNIQUE` 子串匹配：包装错误或其他驱动错误里碰巧带这个词时，`CreateRun` 会被误判成 `ErrDuplicateRun`（服务端 mint 换后缀重试），`AppendEvent` 误判成重复事件，`AllocateVMID` 会把真实失败当已占用而悄悄跳过号段。
- 终态写失败时不再提前释放 vmid：verdict 说 VM 还活着（保留现场/teardown 失败）时，此前 finalize 失败早退 → defer 把号段释放，下一个 run 拿到同一个 vmid，两边都以为独占、clone 直接撞车。现在失败路径同样保留预留，等 Reap 证实销毁后再释放。
- CLI 参数本地校验与服务端错误映射：位置参数此前被静默忽略（`snapshot upload ... /tmp/x.tar` 会丢掉位置参数改传 stdin 并打印成功）；服务端 4xx 一律折成 20（可重试），缺 `--project` 这类永久性参数错误会被 agent 反复重投。现在 4xx（408/429 除外）→ 30、必填旗标本地校验；`user add --org` 只接受 viewer|runner|admin（maintainer 是项目角色，建出来的账号 org 权限全为 false，服务端也不再接受）。
- 源码快照回收改按「是否还有非终态 run 在用」判定：此前按 source_snapshots 登记行计数，而登记行只在删项目时清理，引用数恒 >0，`sources/<tarSHA>.tar` 永远回收不掉，状态目录单调膨胀到磁盘写满（每次上传上限 256MiB）。文件回收时登记行一起清。
- 脱敏词表与上传扫描器对齐（共用 `internal/credential`）：扫描器认的 sk_live_/glpat-/npm_/dop_v1_/AIza/JWT 此前原样进归档与 API 出口；敏感键名扩到 aws_secret_access_key/private_key/encryption_key/signing_key 一类。preKey/fullKey/idempotency_key 不是凭据，保持不脱敏。
- 源码上传扫描器不再把散文与普通代码当凭据：此前 "bearer tokens for authentication"、"access_token = get_token()"、"PVEAPIToken = PVEAPIToken" 都被判成泄密，合法源码整包被 400 拒掉。赋值型规则改为「值像凭据才算」（长度、含大写或数字、非占位符）；词表抽到 `internal/credential`，上传侧与脱敏侧共用。
- `--token` 不再把 PAT 写进 usage 文本：旗标默认值此前取自 `PVE_CI_TOKEN`，`--help` 或旗标拼错都会把管理员 PAT 打进终端记录与 CI 日志；默认值留空、环境回落移到用的时候。同时 PAT 与 session cookie 改为互斥（此前两者同发，服务端直接 400 dual_credentials，登录后想改用 PAT 必然撞上）。
- `reap --execute` 有代码级角色门禁：此前只有 `--execute --yes` 两个旗标，任何能读状态目录的交互会话都能销毁 9xx VM。现在交互会话直接拒绝（exit 20），非交互环境还必须显式声明 `PVE_CI_SCHEDULER_ROLE=scheduler`；调度脚本（reap.sh / cron 示例 / launchd 模板）已带上声明并有契约测试钉住。
- 读口令不再等 EOF：交互终端输入密码按 Enter 即完成（此前 `io.ReadAll` 读到 Ctrl-D，首装建管理员/登录直接卡在终端上）；管道输入只读一行、无换行结尾也能取到。
- 崩溃恢复收口不再丢销毁证明：unreachable 的 run 在缺席证明通过时直接收口，终态说「没销毁」、审计里没有 destroyed 事件。现在按 destroy_issued 补写 destroyed + cleanup.destroyed=true；证据写不进就保留非终态与分配（未收敛 run 的分配不再被 GC 循环提前释放），下一轮再收口。
- 宿主降级审计不再丢事实：审计写失败时把故障文本留在内存，恢复路径先补写故障审计再写恢复（顺序固定 失败→恢复）。此前「故障轮 → 立即恢复」时故障事件永久缺失，事后查不到宿主失联过。
- 服务端 mint 的 run id 截项目 slug 到 8 字符（与 CLI 同口径）：此前不截，64 字符的项目名会让 `ci-<runID>` 超出 VM 名预算，clone 在控制器侧被自己拒、run 直接失败；同时导出 `pvetransport.ValidVMName` 供调用方复用同一套名字校验。
- 孤儿 ISO 回收认服务端 mint 的 run id：正则此前只认 4 位后缀，服务端的 8 位 hex run id 匹配不上，ISO 永远回收不掉；改成只抠 run id，合法性交给 `schema.ValidRunID`。
- 残留检查认全 PVE 卷形：此前只认块存储（`local-lvm:vm-912-disk-0`），目录型存储的卷（`local:912/vm-912-disk-0.qcow2`/`.raw`）被判成「卷已清」，随后把仍在使用的 vmid 释放掉，残留 VM 无人回收。两处正则（`reVMVolid`、`vmidVolRe`）同步放宽。
- 控制器与宿主 wrapper 的参数谓词再对齐一批（同一输入两侧不再给出不同结论）：数字槽位改为
  与 wrapper 同宽的纯数字形状（`+950`/`0950`/`+5`/`0600`/`+1` 这类 `Atoi` 能解析、宿主正则
  会拒的写法现在在控制器就被拒）；描述锚点按 wrapper 规则拒 `..` 子串并限 512 字符；ISO volid
  拒 `..` 子串，避免出现"建得出、`iso-delete`/`sha256` 删不掉"的残留；`qm-clone` 的描述与
  `qm-set-description` 同规则。`expect_eof` 现在也能识别"最后一行没有换行"的多余输入；
  framed 载荷的耗尽检查改用 `head -c 1` 探字节（`read -N` 需要 bash >= 4.1，在旧 bash 上报错
  返回 2，会让守卫静默失效）。
- 续上批：`pvesh-get` 读路径里的 VMID 改为与宿主 `check_vmid_read` 同口径（只放行模板 VMID 或
  9xx，此前控制器放行 1–999999，运行期才被宿主拒）；`qm-set-scsi-iso` 的 `,media=cdrom` 形式
  补上 `..` 子串拒绝的两侧用例；`FileRead` 的 `offset` 上限与宿主 `RE_OFFSET`（15 位）对齐；
  写动词 `slotVmid` 的 9xx 形状校验补测试；删掉未被任何动词使用的 `slotCount`/`slotOffset`
  槽位与宿主侧已无调用方的 `check_single_line`；恢复演练在动手前检查 `sqlite3`/`rsync` 是否存在；
  wrapper 的 `TEMPLATE_VMID` 与 ci.json `vmid.template` 必须一致的约束写进
  `deploy/pve-host/pve-ci-host` 头部注释与 `deploy/lxc/README.md`。
- 归档目录命名空间收口（跨租户证据注入的口子）：ci.json 的 `project` 现在必须是合法项目
  slug（`schema.ValidProjectSlug`），`../` 之类的值在配置期就归类 `config_invalid`；
  `writeRunArchive` 追加"归档必须留在 StateDir 之内"的兜底检查；`runner` 在服务端路径下要求
  ci.json 的 `project` 与 run 所属项目一致，不一致即 `config_invalid`（此前 A 项目的 run 能把
  自制证据写进 B 项目的归档树）；读回侧 `archiveDir` 只认归档 namespace 的叶子布局
  （`<project>/<YYYY>/<MM>/<DD>/<runID>`）且必须属于该 run 自己。
- 租户边界补进结果缓存与 run id：`IdentityInputs` 增加 `project`（preKey/fullKey/identity 都带项目维度），
  跨项目即使上传字节相同的 ci.json 与快照也不会互借缓存或合并 run（此前的"跨项目借用已通过
  结论 + 泄漏他项目 run id"因此不可达）；run id 的随机后缀从 16 bit 提到 32 bit，撞号时换后缀重试
  （此前直接返回 ErrDuplicateRun → HTTP 500，且同 run id 会让 ISO/工作目录/远端目录同名）。
- 宿主 `sha256` 动词补 `check_iso_path`（与 iso-path/alloc/put/delete 同口径）：只算
  `template/iso` 下的 `ci-*.iso`，控制器侧同口径先拒，避免把镜像日志/探针变成可读摘要面。
- 备份与演练的落盘面收口：`backup.sh` 的临时目录改 `mktemp -d`（原 `.tmp-$STAMP` 秒级固定名
  会被同秒两次备份互删），并检测备份目录与状态目录同卷（默认告警，
  `PVE_CI_BACKUP_REQUIRE_SEPARATE_VOL=1` 时拒绝出包）；恢复演练的临时目录从 711 改 0700；
  `.gitignore` 补 `*.key`/`*.pem`/`id_ed25519*`/`known_hosts`/`backup.env`/`client.json`；
  `.gitleaks.toml` 恢复"按文件 + 夹具字面模式"精确豁免（CI secrets job 扫全历史，
  假夹具曾让该 job 变红）。
- 脱敏收口到存储与归档判定：`Store.AppendEvent`/`SetVerdict`/`RecordAttempt`/`AppendAudit`
  写入前统一过 `archive.Redact`（worker/reconcile/reap 直接调 `AppendEvent`，绕过了 journal
  层的脱敏）；归档内最终 `verdict.json`（`refreshArchiveVerdict`）同样脱敏，`errorKind` 里的
  构建机/ssh stderr 不再原样落盘。

- 恢复演练（`deploy/lxc/install.md` 第 5 节）修掉四类会把健康恢复误判成失败的问题：回滚前先
  `systemctl stop`（`Type=simple` 下对仍 active 的单元再 `start` 是 no-op，旧版会在进程仍持有状态
  目录时挪目录）、切换前确认 `PREV_DIR` 不存在（`mv` 到已存在目录会嵌套）、就绪等待改为
  `READY_TIMEOUT` 总时限（旧文案写 30 秒、实际最坏 120 秒）、探针的协议/主机/端口/连接地址/CA 与
  age 私钥路径提为可覆盖变量（`addr` 不用回环、证书路径不同时长得误回滚）；`rsync --exclude
  'ci.db-*'` 补引号（未引用会被当前目录的 glob 吃掉，恢复出残留 WAL）；补上 curl/sqlite3/rsync/age
  依赖说明与 age 私钥的生成、存放步骤；暂存目录移到 `/var/lib/.pve-ci-restore.*` 与状态目录同盘，
  切换为原子 rename。`deploy/lxc/acceptance-phase1.md` 里"先停服务再校验"的旧顺序改成只读体检并
  标注已废弃。
- 宿主 wrapper 参数硬化：`iso-put`/`mirror-put` 帧头只接受严格单空格两字段与规范十进制
  （无前导零、最多 13 位，上限 1TiB，与 controller 的 `maxIsoBytes` 同宽），`iso-alloc`
  同样受上限约束；帧头参数行 4096 字节上限、guest argv 8192 上限与控制器对齐；写完核对
  stdin 无多余字节；`mirror-put` 先写临时文件再追加，短帧/超帧不再在目标日志留下半截；
  行式动词在解析前拒绝含 NUL 的参数块。
- 真机验收驱动修复：host wrapper 的引号正则、`dd` 短读截断（`fullblock`）、零参数动词空 stdin、
  ISO volid 大小写与 `,media=cdrom`、guest 参数 Windows 路径、Linux ISO 构建器优先 `genisoimage`
  （Debian 12 xorriso 无 UDF）；Windows 构建机改用 `%SystemRoot%\System32\tar.exe`，
  Git Bash 的 GNU tar 会把 `C:\` 当远端主机。
- `run wait` 改为在总超时内轮询（服务端单次等待上限 2 分钟）。
- 远程 run 子命令的路由与退出码收口：`run events` 之前不在远程白名单里，会掉进本地 `run`
  并被位置参数静默忽略、真开跑一轮；现在 `events` 与 `submit|wait|logs|artifacts|cancel`
  一起路由到远程客户端（`remoteRunVerb` 与 `runRemoteRun` 同表，有测试守住）。
  本地 `run` 现在拒绝任何位置参数并报用法错误（exit 30），不再"吞掉未知子命令继续跑"。
- `run wait` 的退出码按终态 verdict 映射（此前一律 0）：失败/被取消的 run 会返回
  `cliexit` 表里的 10/20/22/30/50，与本地 `run` 和 `skill references/errors.md` 同一张表；
  响应解析不出终态时失败关闭为 20（infra），不报假绿。
- `pve-ci server` 不再因 PVE 不可达或一次 SSH 抖动退出（此前 worker 的 Reconcile 报错直接让
  `worker.Run` 返回、进程 exit 20，systemd 每 10s 重启一次、期间 HTTP API 全挂）：收敛的基础设施
  错误现在降级为「本轮跳过 + 暂停认领排队 run + 审计（`reconcile_failed`，只在进入降级态时记一次）
  + 写 server.log」，按收敛周期重试，宿主恢复后记 `reconcile_recovered` 并恢复认领；
  只有 ctx 取消才退出循环。
- 快照越界统一返回 400 `path_escape`；超限上传按 `Content-Length` 判 413 `snapshot_too_large`
  （客户端对普通文件显式发送长度，并解码错误 code）。
- 归档 `verdict.json` 写入真实失败状态（此前恒为空，GC 会把失败归档当成功处理）；
  准备阶段失败不再泄漏本地 staging ISO/临时目录。
- controller 单元显式设定 `StartLimitIntervalSec=120` / `StartLimitBurst=5`：systemd 默认的
  10s 窗口与 `RestartSec=10` 相等，连续崩溃的重启永远落在窗口之外、计数攒不满，单元会停在
  `activating (auto-restart)` 而不是 `failed`——`OnFailure=pve-ci-alert@pve-ci.service` 因此在
  最需要告警的崩溃循环场景整条静默。现在约 40s 的连续失败即判定 failed 并投递告警
  （`internal/config/deploy_test.go` 钉住窗口 > 突发×RestartSec）。
- `run wait|logs|events|artifacts|cancel` 缺 `--run-id` 时在本地就报用法错误（exit 30），
  不再发出 `/v1/runs//wait` 这类必然 404/301 的请求（此前只有 `run get` 校验）。
- CLI 客户端拼 `/v1/runs/<id>` 时把 run id 按单个路径段转义（`url.PathEscape`）：此前直接用
  字符串拼接，`--run-id` 里含 `/` 或 `..` 会改写路由打到别的端点，而不是老实返回 404。
- 崩溃接管的 teardown 补上 ISO 删除（`iso_delete_issued`→`iso_deleted`），接管 verdict 的
  `cleanup.destroyed/isoDeleted` 写实；Reconcile 增加终态 run 的 ISO 残留巡检（保留期/活跃 run 不动）。
- 步骤超时：`taskkill` 的 PID 改走 `/PID` 开关——裸位置参数不是合法语法（真机实测
  `Invalid argument/option`），进程一个没杀，复核窗口跑满后把 `test_timeout` 误判成
  可重试的 `infra_failed`；taskkill 非零退出码与其 stderr 现在进入 poisoned 信息，
  超时终态补记 `durationMs` 与失败原因。
- `build_failed` 的 verdict 带上构建命令的 stderr（编译器诊断在 stderr），并剥掉
  PowerShell CLIXML 序列化块——build-failed run 不产生归档，这是唯一可查的编译错误。
- 源码快照校验接受文档给出的递归 tar（`./` 相对路径与目录项）；普通文件落归档根仍拒。
- 备份单元的 `OnFailure=` 从 `[Service]` 段移回 `[Unit]` 段——systemd 忽略其他段里的
  该键（journal 警告 Unknown key），备份失败告警此前整条失效；install.md 补上
  `systemctl enable --now pve-ci-backup.timer` 步骤与 LXC 独立卷挂载配方。
- server 的配置项 `queueDeadline` / `maxSourceBytes` 现在真正生效（此前分别被 flag 默认值 30m
  与硬编码常量 256MiB 盖掉，改配置重启无效果）：`--queue-deadline` 未显式给出时取配置值
  （显式 `0` 仍尊重），快照上限改由 `server.maxSourceBytes` 决定（未配置回退 256MiB）。
- 崩溃接管窗口从「运行预算（默认约 2h05m）」降到分钟级：运行租约 TTL 改为 2× 收敛间隔
  （默认 2 分钟），执行期由心跳按 TTL/3 周期 `RenewLease` 续租；续租发现租约已不属于本实例时
  失败关闭——取消运行上下文，避免与接管者同时操作同一台 VM。worker 的 `StopGrace` 不再参与
  租约时长。
- `run logs` 缺少 `--step` 时本地就报用法错误（exit 30），不再发出服务端必然 400 的请求；
  `run wait` 默认总超时从 30s 改为 15m（原来几乎必然超时）。
- `run submit` 现在把 `--keep-on-failure`/`--no-destroy` 与显式 `--coalesce=false` 透传给服务端
  （默认仍不传 `coalesce`）。
- server 模式下的 `status`/`audit` 在只有 `ci.db` 没有 `ledger.jsonl` 时打印 stderr 提示
  （stdout 的 JSON 不变），避免管理员看到「看起来没有 run」。
- 控制器单元失败会触发 `pve-ci-alert@pve-ci.service`（备份失败触发 `pve-ci-alert@pve-ci-backup.service`），
  告警模板里的 `journalctl -u %i.service` 指向真实单元名——此前 controller 失败没有任何告警出口。
- 发布 ci.json 时按 ciproj 解析校验（不合法返回 400 `config_rejected`），此前只检查 schemaVersion，
  能发布一份永远跑不起来的配置。
- server 启动时在后台探一次 log mirror（put/get/探针删除，最长 60s），失败只告警并写审计
  （审计用 WithoutCancel 落库，探针超时也不会吞掉失败记录），不再等到 run 里以 unknown_op
  静默暴露；探针不阻塞 HTTP 就绪（PVE 不可达时 server 照常起来）。
- `watch-alerts.sh` 有了保留策略：只清理已投递成功的告警文件（默认 200 个 / 14 天），未投递的保留
  待重试；「没有投递通道」的提示按文件只提示一次；`.delivered`/`.no-channel` 会剔除已不存在文件的记录。
- 备份单元改用 `After=pve-ci.service`（在线 `sqlite3 .backup` 不需要 controller 运行，`Requires=`
  会在停 controller 时把备份拉起来）；controller 单元 `TimeoutStopSec` 从 600 调到 660，覆盖
  stop-grace 与 HTTP 关闭两段各 300s 的上界；SIGTERM 后 worker 超过 stop-grace 仍未停不再以
  exit 0 伪装成正常停止（返回 20，systemd 把这次停止记为失败）。
- 验收脚本取步骤日志改用真实存在的非 builtin 步骤 `run-exe`（builtin 的 `pre-checks` 不产生步骤日志，
  原来的 `--step prechecks` 必然 404）。
- 文档修正：TLS 登录地址改用证书 CN（`hostname -f`）、集群节点名统一 `pve-node-a`、补源码 tar
  生成命令；preflight 文档项数与 `repo`/`identity`/`hmac-key` 描述对齐代码；新增 `.gitattributes`
  固定换行与二进制属性。
- 源码快照的密钥扫描先做字面预筛（`secretPatterns` 每条规则声明必须出现的字面串，窗口小写化后
  命中才跑正则）并响应 ctx 取消：16 条 `(?i)` 正则此前逐条扫满整个 1MiB 窗口（实测约 1.6s/MiB，
  256MiB 上传拖到分钟级），8MiB 干净语料从 17s 降到 0.6s 内；`TestSecretScanOnCleanCorpusIsFast`
  守住性能回退，`TestSecretPatternsMatchSamples` 守住 16 类样本仍能检出。
- `.gitleaks.toml` 的夹具豁免加 `condition = "AND"`：缺省 `OR` 下 paths 一条命中就整文件跳过，
  等于对 source.go 与相关测试文件关闭扫描（gitleaks 8.30 实测：同文件另放的 AKIA… 样式密钥
  OR 报 0 条、AND 报 1 条）。
- 收口竞态：新增 `Store.FinalizeRun`（`state→done` + 写 verdict 做成一条按 epoch CAS 的 UPDATE），
  worker/reconcile/reap/copyToFollowers/settleQueuedFollowers 全部改走它。陈旧 owner（被接管后
  才走到收口的旧实例）或别处已收口的 run 不再被覆盖 verdict，也不再向 follower 复制结果；
  `TestStaleOwnerFinalizeDoesNotClobberAdoptedRun`、`TestFinalizeRunGuardsStateAndEpoch` 覆盖。
- `RenewLease` 只续未过期的活动租约（`expires_at>now`）：此前过期租约仍能续回去，被接管的
  陈旧 owner 的 `watchLease` 永远等不到 ErrNotFound，不会失败关闭取消执行；
  `TestRenewLeaseRejectsExpiredLease` 覆盖。运行期心跳按 TTL/3 续租（TTL 下限 2s），
  `TestLeaseLostCancelsRun` 改用「时间跨过 TTL」模拟真实接管条件。
- 收敛轮里的时间判断改用收敛结束后的时钟：`Reconcile` 可能耗时数分钟（销毁 VM、SSH 超时），
  此前 `RunOnce` 仍拿收敛开始时的 `now` 比队列截止、取队首与起租约，会把早已 `queue_refused`
  的 run 认领下来跑一整轮；`nextReconcile` 同样按结束时刻推。
- 降级期间（上一轮收敛失败）只做纯存储收口：新增 `Store.OverdueQueued`，`RunOnce` 在
  `w.degraded` 分支照常按队列截止拒绝过期 run 并结算 follower，而不是让整条队列原地等待——
  此前 PVE 不可达时过期 run 会一直挂在 queued，直到收敛恢复。降级仍不认领新 run。
- `adoptOrAbort` 的 `running→unreachable` CAS 冲突（并发取消、别处已收口）视为良性竞态：
  跳过该 run 并继续收敛，不再上抛导致整轮记 `reconcile_failed`、把 worker 打进降级态，
  也避免在对方已收口之后再去动那台 VM。

- 本地 `pve-ci run` 的 stdout（verdict 帧）与 stderr（进度）统一先过脱敏：此前只有服务端出口脱敏，
  errorKind 与构建机/ssh 的 stderr 会把内网地址、路径、token 从本地出口放出去。
  脱敏不再吞掉 PVE UPID（`UPID:...` 整段保留，否则归档里查不到任务号），
  且 verdict 的功能字段（status/archive/cleanup.retainUntil）脱敏后仍然可用。

- Windows 构建产物的 manifest 行此前把产品名直接拼进 PowerShell 双引号串：名字里带
  `$`、`"`、`` ` `` 时脚本被改写、命令注入或直接语法错。产品名改为单引号字面量
  （内部 `'` 双写），`TestMainScriptQuotesProductNameAsLiteral` 守住。

- run id 语法只留一处事实来源：`pvetransport.ValidRunID` 改为委托 `schema.ValidRunID`，
  两边各自维护的正则此前会漂移（一边放宽、一边收紧时，客户端能拼出服务端拒绝的 id）。
  `TestValidRunIDAcceptsBothMintedShapes` 钉住两种真实形态（CLI 4 字符、服务端 8 hex）。

- 发布 ci.json 时补三件事：拒绝 `project` 与 URL 项目不一致的配置（此前能发布，随后每轮 run
  都 config_invalid；归档路径第一段也来自它）；校验失败文案先脱敏再回显（校验器会 `%q` 回显
  duration/step id/path，被粘进来的 token/口令会跟着出去）；项目不存在按 404 而不是 400 报。
- 删除项目的成功审计改在 GC 完成后的上下文里写：客户端在 GC 期间断开时，此前审计随
  request 上下文取消一起丢掉（项目已删、账本里却没有删除记录）。

- 快照上传超限补上分块（无 Content-Length）这一路：此前只在有 Content-Length 时判 413，
  分块上传可以一路灌到上限外才失败（连接被服务端掐断，客户端拿不到 413 与原因）。
  `TestChunkedOversizeUploadReturns413` 守住。
- 上传临时文件（`.upload-*`）有 GC 了：上传进程被杀的残留此前永久堆在状态目录里。
  `source.PruneUploads` 按 24h 窗口回收，server 的 GC 循环每轮调用；
  快照清理遇到「统计时还在、删除时已经没了」不再当成失败（ENOENT 视为已消失）。

- log mirror 启动探针的清理不再被调用方的 ctx 取消连坐：探针删除此前用同一个 ctx，
  探针超时（宿主慢）时删除请求一起被取消，探针文件留在宿主上。现在清理用
  `context.WithoutCancel` + 20s 独立超时（`TestLogMirrorProbeCleansUpAfterContextDeadline`）。
- 启动探针的审计 result 改用统一词表（ok/denied/failed/error）：此前写的是 `fail`，
  查审计时与其它入口对不上；探针超时放宽到 120s（3 个顺序 SSH 动词，单次 ConnectTimeout 10s，
  60s 会让慢宿主上的探针必然超时）。

- 排队上限与快照上限两面口径统一：config 的 `queueDeadline: "0s"` 现在表示不限（此前 0 被当作
  「未配置」静默换回默认 30m）、负值在 config 与 `--queue-deadline` 两面都直接拒绝
  （此前负值被 worker 当成「不限」，静默放宽了策略）；`maxSourceBytes` 上限对齐快照解包的
  硬上限 512MiB（此前能配到 600MiB 之类，上传收得下、解包才炸成 infra）。
  `server --queue-deadline <负值>` 走真实命令路径退出 30（`TestServerCommandRejectsNegativeQueueDeadline`）。

- 降级状态不再只活在进程里：`/healthz` 与 `/readyz` 的 JSON 增加 `degraded` 字段
  （readyz 仍返回 200，降级不是不可用），运维能直接看出「队列在等宿主实况」而不是猜。
- 收敛审计不再被吞：`reconcile_failed`/`reconcile_recovered` 写失败时留待下一轮补写
  （此前 `_ = AppendAudit` 一失败就永久丢事件，而 `degraded` 已置位、后续失败不再重试）；
  同一场降级事故跨进程重启只写一条（判重看审计表里最近一条收敛事件，不看内存标记）。
  `degraded` 改用 atomic：HTTP 出口会在另一个 goroutine 读它。

- `watch-alerts.sh` 的清理与状态文件收口：`RETAIN_*` 配错时不再连 `.delivered`/`.no-channel`
  的收缩一起跳过（此前状态文件只增不减）；`RETAIN_COUNT`/`RETAIN_DAYS` 最小按 1 处理
  （此前 `0` 会把已投递告警一次清空）；中间态临时文件用 `mktemp` 生成并挂 EXIT trap；
  文件名带换行的告警跳过并提示（`.delivered` 按行记录，写进去就是半截记录 + 每轮重复投递）；
  保留判定改用 glob + `sort`，不再用 `ls | while read`。
- 单元与检出的契约补进测试：`TimeoutStopSec` 必须盖住 stop-grace + HTTP 关闭两段（从代码读默认值，
  不在测试里手抄）、备份单元保留 `After=pve-ci.service` 且任何单元不得用 `Requires=`/`Requisite=`/`BindsTo=`、
  `.gitattributes` 必须把 `VERSION`/`*.service`/`*.timer`/`*.tmpl`/`*.yml`/`*.toml` 钉成 LF
  （Windows 检出成 CRLF 会让 Makefile 的 VERSION 校验失败、systemd 单元带 `\r`）。
- 文档补两处：`systemctl stop` 在收尾超过 stop-grace 时以 20 退出并触发 OnFailure 告警是故意的
  （teardown 可能没做完、VM 可能留下）；告警保留上限为 0 时的行为与换行文件名的处理写清。

- `config publish` 被服务端判 400（config_rejected）时退出码从 20 改为 30：20 在码表里是
  「基础设施问题、可按预算重试」，配置写错会被脚本反复重投；30 才是「按 stderr 修配置、不该重试」。
- 文档修正：README 与 `skill/references/errors.md` 此前声称 `run wait` 与本地 `run` 完全同表，
  实际 `cancelled` 一侧是 130（本地进程收到 SIGINT）、一侧是 20（服务端记录的取消请求）。
  行为不变（两侧都有测试钉住），文档改为按入口说清。

- run 的远程子命令白名单收成一处事实来源（`remoteRunVerbs`），用法提示与「意外参数」提示都从它生成
  （此前手抄的提示漏了 `list|get`）；新增测试从 `runRemoteRun` 的分发 switch 里扫出真实支持的子命令，
  与白名单互相校验：分发里加了而白名单没加的子命令会被本地 run 当位置参数吞掉、真开跑一轮。

- 「看起来是 v3 server 模式」的提示收紧：状态目录里只有一枚 `ci.db` 不再作为证据
  （v1 状态目录里可能留着以前跑过 server 的残留，此时提示把人往错方向带），
  必须同时有 `logs/server.log` 才提示。

- 测试缝隙与断言补强：run id 的随机源从包级变量挪进 `Deps.RandHex`（包级变量被测试改写时，
  同包并发用例会撞上）；runner 的 project 不一致用例除 failureClass 外还断言错误文本点名两个项目名。

- 归档 GC 在水位压力下改为按需回收：每删一份重新检查可用空间，恢复水位即停止；此前压力
  标记只在循环前算一次，可用空间只差一点也会把保留期内的成功归档一次性全部删光
  （证据不可恢复）。

- 源码快照密钥扫描重做并加上预算：16 条 `(?i)` 正则改为「字面前缀 + 左守卫在 Go 侧」的变体与
  Aho-Corasick needle 预筛（逐字节重扫变成 RE2 前缀快扫，密集语料约 134 倍提速，256MiB 最坏
  从 ~312s CPU 降到秒级）；扫描按估算 CPU 纳秒计费（每上传字节 300ns、10s 绝对上限、100ms
  下限），超限失败关闭：不落盘、不登记，返回 413 `snapshot_scan_budget_exceeded` 并写 denied
  审计（reason=scan_budget），不再落进 `invalid_snapshot` 让客户端原样重试。

- 本地 `run` 的流水线内部失败统一退 50 并补发终帧：终态事件（`verdict_final`）写账本失败或
  `Emit.Final` 失败时，verdict 已降级为 `internal` 却仍退 20（infra，可重试），且 stdout
  一帧 verdict 都没有，违背 README 的「stdout 只有一帧最终 verdict JSON」。现在按
  `cliexit` 码表退 50，并在失败分支把降级后的终帧发出去。

- 租约续租持续失败（非 `ErrNotFound`，如 DB 抖动）不再无限重试：`watchLease` 只在续租
  成功时记住时刻，距上次成功续租满一个 TTL（租约已在库里过期、可被另一实例接管）
  就取消执行，避免两个实例同时操作同一台 VM。新增故障注入名 `lease_renew_fail`。

- `Submit` 计算 pre_key 不再访问宿主：此前每次提交都经 SSH 跑一次 `qm config <template>` 取模板
  摘要，宿主不可达/降级期间提交直接 500，违背「降级时服务仍在线、仍能收 run 排队等收敛」的承诺；
  且与 spec §13.1 不符——preKey 只含模板逻辑选择（一期为 `vmid:<n>`），解析后的模板摘要只进
  envFingerprint/fullKey/identity（runner 与 CLI 已同口径）。

- SQLite 热路径索引补齐：runs 的队列选取（cluster/state/attached_to/deadline）、按 preKey 合并、
  follower 查询、非终态扫描、按 tar_sha 引用计数、按项目/时间列表，以及 audit_log 按
  action/target 的查询与 lease 的 epoch 查询此前全是全表扫，run 历史增长后 worker 每轮轮询
  线性变慢。补齐索引（`CREATE INDEX IF NOT EXISTS`，已有库在下次 Migrate 时自动生效），并加
  EXPLAIN QUERY PLAN 测试钉住这些查询不得退化为不带索引的 SCAN。

- 状态库 schema 有了版本化升级路径：此前 `Migrate` 只执行 schema.sql（全部
  `CREATE ... IF NOT EXISTS`）并在空表时写死 `version=1`，已有库无从升级、版本号永不前进。
  现在 `schema_version` 记录已应用到哪一版，`Migrate` 只执行落后版本号的步骤
  （每条步骤与版本号同事务提交、失败整条回滚），库版本比本二进制新时拒绝（fail closed）；
  启动门禁按 `store.SchemaTargetVersion` 比较，落后提示跑 `server migrate`、超前提示换二进制。
  新增两条迁移：v2 热路径索引（上一提交的索引改为迁移步骤，已有 v1 库经 `server migrate`
  补上），v3 回填旧版 `source_snapshots.created_at=0` 存量行（按最早引用该快照的 run 时间，
  只延长保留窗口）。`deploy/lxc/install.md` 升级/回滚一节按新口径改写（迁移后再回滚必须用
  升级前快照恢复数据库）。

- `--run-deadline` 成为单 run 总预算：此前每个 attempt 各自 `WithTimeout(runDeadline)`，
  3 次 attempt 最坏放大到 3× 预算 + 退避。现在 worker 在 run 开始时定下唯一截止时刻，
  每次 attempt 只拿到剩余时间；预算耗尽就不再退避也不再发起新一轮，按上一轮结果收口。
