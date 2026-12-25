# pve-ci

在 Proxmox VE 上跑一次性 Windows 虚拟机的机器级回归：一条命令完成"构建 -> 克隆模板 VM -> guest 内跑步骤 -> 出 verdict -> 销毁 -> 归档"，失败时保留现场取证，成功时证明环境已被销毁。

目标是替代"手动开一台测试机、装好、跑一遍、再手工清理"的流程，让每次回归都有可核对的证据，而不是一句"我这边试过了"。

## 工作方式

```
ci.json ──> build steps ──> clone template VM ──> QGA 驱动 guest 步骤
                                                        │
   archive (日志/证据/verdict) <── teardown 证明 <── 两阶段裁决 <──┘
```

- **模板 VM**：一台已 sysprep 的 Windows 模板（示例配置用 VMID 899），克隆出来的临时 VM 补 virtio 驱动、无人工配置。
- **guest 步骤**：所有步骤通过 QEMU Guest Agent 执行，主机不依赖 guest 内 SSH/RDP。
- **两阶段裁决**：断言类失败与基础设施类失败分开计，`test_failed` 不会被自动重跑掩盖。
- **销毁证明**：成功路径断言 VM 与临时 ISO 都已被删除并留痕；`--keep-on-failure` 才保留现场。
- **结果缓存与 spare**：同源同配置命中缓存直接出结论；空闲时预热 spare VM 缩短冷启动。

## 安装

发布产物挂在 GitHub Releases 上：每个版本给出 `pve-ci-<version>-darwin-amd64`、`-darwin-arm64`、
`-linux-amd64`、`-linux-arm64` 四份自包含二进制（`CGO_ENABLED=0` 静态构建，无运行时依赖）与 `SHA256SUMS`。
取本机这一份和校验文件下来，先验再装：

```sh
sha256sum -c SHA256SUMS      # macOS 没有 sha256sum 时用：shasum -a 256 -c SHA256SUMS
install -m 0755 pve-ci-<version>-<os>-<arch> /usr/local/bin/pve-ci
pve-ci --version             # 形如：0.1.0 (contract 3, commit 1a2b3c4)
```

从 `v0.1.1` 起每份二进制还带 SLSA build provenance（由发布流水线用 OIDC 签发，不发签名文件），
所以除了"字节没坏"还能问"是谁建的"：

```sh
gh attestation verify ./pve-ci-<version>-<os>-<arch> --repo MisonL/pve-ci \
  --signer-workflow MisonL/pve-ci/.github/workflows/release.yml --deny-self-hosted-runners
```

它证明到哪一步、证不到哪一步，写在 `SECURITY.md`「构建溯源」——别把 attestation 读成可信构建或密闭构建。

一期不提供 Windows 二进制：状态锁用 POSIX `flock`（`internal/lock`、`internal/source`、
`internal/pipeline`），Windows 上没有该符号。被回归的 Windows 是 guest 与构建机，它们不需要这个 CLI。

源码构建（Go 1.27+）：

```bash
git clone https://github.com/MisonL/pve-ci.git
cd pve-ci
make build                   # 产出 dist/pve-ci（本机平台一份）
make dist                    # 产出上面四个平台的二进制 + dist/SHA256SUMS
dist/pve-ci --version
```

一条命令装（Go 1.27+，经 module proxy，不需要 clone）：

```bash
go install github.com/MisonL/pve-ci/cmd/pve-ci@v0.1.1     # 固定版本；@latest 取最近 tag，不是 main
"$(go env GOPATH)/bin"/pve-ci --version                   # 形如：0.1.1 (contract 3)
```

这条路径的两个差别要知道：它不经过 Makefile，所以版本号从 Go 构建信息里取，且没有 `vcs.revision`，
`--version` 就不带 commit；它也不在发布流水线的范围内——Release 的 `SHA256SUMS` 与 build provenance
只覆盖 Releases 上那四份附件，`go install` 装出来的字节是你自己机器上编译的，要溯源请按源码构建那节
自己比对。给 agent 配环境时建议钉版本号而不是 `@latest`：契约位一变，`pve-ci skill check` 就会拒配，
`@latest` 会把这件事变成一次随机的早上。

## 快速开始

先挑对路径：

- **已经有控制器**（server 模式，v3，一期部署形态）→ 看下面的 A
- **还没有控制器，要自己搭** → 按 `deploy/lxc/install.md` 装控制器（LXC、systemd、TLS、备份、告警），再回到 A
- **单机 v1 本地流程**（已退休，只剩存量机器）→ 见文末「附录：v1 本地流程」

### A. 连到现有 server

前置只有三样：控制器地址、它的 CA 证书（服务端是自签的）、一枚凭据。项目名用 `project list` 查，别靠记忆。

```bash
pve-ci login --server https://<host>:8165 --name <account> --cacert <server-ca.pem>
pve-ci info                      # 版本 / 契约号 / degraded（这条不需要凭据）
pve-ci project list              # 有哪些项目
pve-ci capacity                  # 容量水位；同时证明凭据有效
```

跑一轮回归。`ci.json` 由有 `publish_config` 角色的人发布，agent 只拿 sha 提交——这条边界是故意的，
agent 拿不到改断言的能力就不会把红跑成绿：

```bash
pve-ci config publish --project <p> --file examples/hello-win/ci.json    # 输出里第一个 sha 就是 --config-sha
tar -C examples/hello-win -cf /tmp/src.tar .                            # tar 的根目录必须是被测项目目录
pve-ci snapshot upload --project <p> --file /tmp/src.tar                 # 输出 tarSha
pve-ci run submit --project <p> --tar-sha <tarSha> --config-sha <configSha>
pve-ci run wait --run-id <id> --timeout 15m
pve-ci run logs --run-id <id> --step <step-id>
pve-ci run artifacts --run-id <id> --out /tmp/archive.tar
```

新项目怎么建、成员和 PAT 怎么发、每步的验收判据见 [`docs/usage.md`](docs/usage.md)；
升级、备份恢复、告警与容量预期（一期是**串行** lane，一次只跑一个 run）见
[`docs/operations.md`](docs/operations.md)。给 agent 用的零旗标接入方式在下一节。

### B. 从零部署控制器

```bash
git clone https://github.com/MisonL/pve-ci.git && cd pve-ci
# 部署 runbook：deploy/lxc/install.md（宿主 wrapper 见 deploy/pve-host/README.md，
# 模板 VM 构建见 scripts/guestbuild/README.md）
```

## 命令

| 命令 | 作用 |
| --- | --- |
| `run` | 本地（v1）模式跑一轮完整回归，输出 verdict JSON |
| `run list --project <p>` | server（v3）模式列出该项目的 run；默认最近 50 条，翻页用 `--limit <1..200>` 配 `--offset <n>` |
| `run get --run-id <id>` | server（v3）模式查看单个 run |
| `status` | 本地（v1）模式查看当前 run/租约；`--reconcile` 收敛账本。server 模式下别用它取现状：拒绝只在控制器的状态目录成立，工作站上它会 exit 0 返回陈旧的本机账本 |
| `logs --run-id <id>` | 本地（v1）模式读归档日志（默认脱敏视图） |
| `reap` | 回收泄漏的 VM/锁：本地（v1）模式直接跑，server（v3）模式加 `--server <url>`；`--execute` 有代码级门禁：交互会话直接拒绝（exit 20），非交互还需 `PVE_CI_SCHEDULER_ROLE=scheduler` |
| `preflight` | 开跑前自检（16 项：仓库状态、PVE 版本、模板、存储水位、备份窗口、VMID 余量、锁与时钟等），不 ready 直接给处置建议；**只用于 v1 本地流程**（server 模式用 `clusters` / `capacity` / `run list`） |
| `precheck-wrapper` | 调度链前置：只有退出码 0 才触发真正的 run |
| `template verify` | 核对模板 VM 的驱动/防火墙/无人值守状态 |
| `spare status\|provision` | 预热 spare VM |
| `supervisor tick\|install\|uninstall` | 定时清理与告警的看护进程 |
| `audit` | 账本与归档的一致性核对；`--server <url> [--project <p>]` 读 server 侧审计流水（需 read_audit） |
| `skill install\|where\|check` | 安装随仓库分发的 agent skill |
| `snapshot upload --project <p>` | 上传源码快照（server 模式，stdin 或 `--file`） |
| `config publish --project <p>` | 发布 ci.json（server 模式，服务端校验并返回 sha） |
| `config list --project <p>` | 列已发布配置的 sha（倒序，第一条即生效配置；runner 也能读，配置原文需 publish_config） |
| `token create\|revoke\|list --project <p>` | 项目 PAT 管理（server 模式）：`create --out <文件>` 把明文写进 0600 文件、stdout 只留 id；`list --all` 清点全组织 PAT（需 org 管理员） |
| `project create\|list\|delete` | 项目创建/列出/删除（server 模式，需相应角色；`list` 只回调用方可见的项目） |
| `project member list\|add\|remove --project <p>` | 项目成员与角色（server 模式，需该项目的 admin，org 管理员亦可；`add` 用 `--user <id> --role viewer\|runner\|maintainer\|admin`） |
| `whoami` | 当前凭据的身份与 PAT 作用域（server 模式；审计只记 actor，共用凭据时用它确认「我是谁」） |
| `info` | server 握手：版本、契约号、`degraded`（server 模式；无需凭据，新机器上第一条该跑的命令） |
| `watch` | 健康巡检（server 模式）：查 `/readyz` 的 `degraded`/`status` 与备份集新鲜度，异常退 20 并按 `PVE_CI_ALERT_CMD` 投递去重后的告警；由 `deploy/lxc/pve-ci-watch.timer` 每 5 分钟跑 |
| `passwd` | 自助改口令（server 模式；成功后当前会话与该账号全部 PAT 立即吊销） |
| `user add\|list\|disable\|enable\|password` | 本地账号管理（server 模式，需 org 管理员） |
| `cluster add` / `clusters` | 注册集群 / 列出集群（server 模式，需 org 管理员） |
| `capacity` | 查看各集群的 VM 容量水位（server 模式） |
| `login` | 登录 server（会话 cookie；也可用 `--token`/`PVE_CI_TOKEN` 走 PAT） |
| `logout` | 吊销当前会话并清掉本地凭据（指向别的 server 或用 PAT 注销时保留本地会话，见 stderr） |
| `server` | 启动 server（`migrate` 子命令做版本化结构迁移） |
| `vm destroy --vmid <9xx>` | 逃生舱：单台 9xx VM 的销毁预览（`--execute --yes` 才执行，exit 4 预览） |

### server 模式（v3）

server 模式使用 state 目录中的 SQLite `ci.db`。先登录，再通过远程 run 命令操作服务端：

```bash
pve-ci login --server https://<host>:8165 --name <account> --cacert <server-ca.pem>
pve-ci info                         # 开场检查第一条：版本、契约号、degraded（无需凭据）
pve-ci project list                 # 有哪些项目、核对项目名拼写
pve-ci capacity                     # 容量水位（allocations 为 null 表示当前没有分配）；也证明凭据有效
pve-ci clusters                     # 集群清单（含节点地址）：仅 org 管理员，runner PAT 会 403
pve-ci run list --project <project> # 有没有 run 在跑或排队
pve-ci run list --project <project> --limit 20 --offset 20   # 翻更早的 run
pve-ci config publish --project <project> --file <ci.json>
pve-ci snapshot upload --project <project> --file /tmp/src.tar
pve-ci run submit --project <project> --tar-sha <sha> --config-sha <sha>
pve-ci run wait --run-id <id> --timeout 15m
pve-ci run logs --run-id <id> --step <step-id>
pve-ci run events --run-id <id>
pve-ci run artifacts --run-id <id> --out <archive.tar>
pve-ci run cancel --run-id <id>
pve-ci run get --run-id <id>
```

服务端是自签证书，远程命令都要带 `--cacert <server-ca.pem>`（或环境变量 `PVE_CI_CACERT`，显式旗标优先），
否则只报 `x509: certificate signed by unknown authority`；非交互登录时口令从 stdin 读。
会话 12 小时到期、空闲 2 小时失效；agent 与无人值守应签发项目 PAT：
`pve-ci token create --project <project> --role runner --out <文件>`——明文只落进那个 0600 文件，
不带 `--out` 才会打到 stdout（它会进终端记录和 agent transcript，别那样用）。三件凭据进了环境，
命令就零旗标：

```bash
set -a; . ~/.config/pve-ci/agent.env; set +a   # PVE_CI_SERVER / PVE_CI_TOKEN / PVE_CI_CACERT，文件 0600
pve-ci config list --project <project>            # 第一条 sha 就是 --config-sha 要填的
pve-ci snapshot upload --project <project> --file /tmp/src.tar
pve-ci run submit --project <project> --tar-sha <tarSha> --config-sha <config list 第一条>
pve-ci run wait --run-id <id> --timeout 15m
```

两条最容易踩的口径：`--config-sha` 取 `pve-ci config list --project <project>` 的**第一条**（服务端按
发布时间倒序，第一条即当前生效配置；自己算文件哈希会得到括号里那个 local 值，填进去必然
`config_invalid`）；`run list --project <名字>` 对不存在的项目同样回空数组、退出码 0，项目名一律用
`pve-ci project list` 查。runner 角色的 PAT 可以提交、等待、读日志、取消自己的 run、读配置 sha 列表，
但**发布 ci.json 与账号管理会被拒（403）**——这条边界是故意的，agent 拿不到改断言的能力，就不会把红跑成绿。

角色矩阵、新项目接入七步、成员管理与 `passwd` 的连带吊销见 [`docs/usage.md`](docs/usage.md)。
`clusters` / `capacity` / `user list` / `token list` 的输出本身已是 JSON，不接受 `--json`；
`run logs` / `run artifacts` 是流式字节，也不适用 `--json`。每份 run 只有一份归档，没有第二个附件序号可取。

`run wait` 的退出码与 verdict 的 `failureClass` 使用同一张 failureClass 语义表，但 `cancelled` 有入口差异：本地 `run` 进程收到 SIGINT 返回 130，服务端记录的取消（`run wait` 的 `cancelled` 结论）返回 20；`run cancel` 本身只发出取消请求，成功返回 0，取消结果由之后的 `run wait` / `run get` 反映。`passed` 返回 0，`no_change` 返回 5，`test_failed`、`test_timeout`、`build_failed` 返回 10，`infra_failed`、`infra_timeout`、`aborted`、`build_infra_failed` 返回 20，`queue_refused` 返回 22，`config_invalid` 返回 30，`internal` 返回 50。服务端返回的结果不是 `done` 或缺少 verdict 时返回 20。

内嵌只读 Web UI 入口是 `https://<host>:8165/`，登录页是 `https://<host>:8165/login`。
表里每行给出 run、项目、状态、结论、`config`（这次跑的是哪份已发布配置，前 12 位，完整 sha 在
单元格 title 里）与开始时间；接的是 `GET /v1/runs` 的 `configSha`，对 0.1.1 之前的服务端显示 `-`。

`run submit` 与本地 `run` 使用同一套旗标语义：`--keep-on-failure` / `--no-destroy` 保留失败现场（需用户明确同意后再用），`--force` 只绕过结果缓存，`--coalesce=false` 关闭同内容 run 合并；`--idempotency-key` 用于可安全重试的提交。

## 项目配置

一个项目一份 `ci.json`，描述构建步骤、guest 步骤、VM 规格与断言。示例是 [`examples/hello-win/`](examples/hello-win)：一个只能在 Windows 上构建的十几行 Go 程序，用 `RtlGetVersion` 读真实内核版本；构建产物由 `peSubsystem` 守卫确认为 PE32+ 控制台程序，再在 guest 里跑一遍并断言输出。

核心不绑定任何具体项目：`ci.json` 从目标仓库或 `examples/` 传入，`run` 的 ID 由项目名派生。仓库里没有真实项目名、内网地址或凭据。

## 仓库结构

```
cmd/pve-ci/          CLI 入口与各子命令
internal/pipeline/   流水线编排、裁决、租约、reap
internal/pvetransport/ PVE API 与受限主机通道（含参数白名单）
internal/guestassets/ guest 侧脚本与素材
internal/verdict/    verdict schema
internal/archive/    归档与脱敏
scripts/guest/       guest 内执行的 PowerShell 步骤
scripts/guestbuild/  模板构建期脚本（构建 runbook 见 scripts/guestbuild/README.md）
deploy/              systemd/launchd/cron、LXC 部署单元与告警巡检（pve-ci-watch）
skill/               随仓库分发的 agent skill
examples/            示例项目（Windows 专属小程序 + ci.json）
docs/                文档地图（README.md）、使用者（usage.md）与运维（operations.md）手册
docs/superpowers/    设计与实施计划
```

## 状态

- v1（CLI + 单机账本 + 调度链）已实现并合并 `main`，在真实 PVE + Windows 模板上跑通端到端。
- v3 一期（`pve-ci server` 单进程、SQLite、本地账号、多项目/多 agent、`windows-ci` 构建后端）
  已实现并在真实 PVE + LXC 控制器 + Windows 构建机上完成全链路验收（正向、负向矩阵、崩溃接管、
  备份恢复与升级回滚演练）：
  - 设计：`docs/superpowers/specs/2026-12-15-pve-ci-v3-architecture-design.md`
  - 计划：`docs/superpowers/plans/2026-12-16-pve-ci-v3-phase1.md`
  - 部署：`deploy/lxc/README.md`、`deploy/lxc/install.md`
  - 验收记录：`deploy/lxc/acceptance-phase1.md`
  - 评审：2026-12-24 完成多轮全维度复评（代码/资产/测试、基础设施与生产、文档与仓库卫生），
    P0–P3 清零；问题与处置见 `CHANGELOG.md`，真机复验见 `deploy/lxc/acceptance-phase1.md` §6。
  - 已知边界与残余风险：见 `deploy/lxc/acceptance-phase1.md` §7 与 `docs/operations.md`。
- 发布：`v0.1.0` 起在 GitHub Releases 提供各平台二进制与 `SHA256SUMS`（推 `v*` tag 由
  `.github/workflows/release.yml` 构建、校验后发布）。

## 约定

- 不提供绕过 CLI 直接 `ssh`/`qm`/`pvesh` 的路径：所有 PVE 调用都经过参数白名单校验。
- 不提供"改断言/改账本/跳步"的旗标。失败就是失败。
- 归档默认脱敏：主机地址、MAC、SID、token、口令不会原样落盘或回显。
- 变更记录见 [`CHANGELOG.md`](CHANGELOG.md)。

## 附录：v1 本地流程（已退休，仅存量机器）

v1 是一期之前的形态：控制机上直接放一份 `ci.json` 与 JSONL 账本，CLI 经 SSH 直连 PVE 宿主执行受限
wrapper 动词，没有 server、没有多项目。新的部署一律走 server 模式；这一节只保留给还在跑 v1 的机器。

前置：Go 1.27+（源码构建时）；一台 Proxmox VE 节点已建好 Windows 模板 VM，并按
`deploy/pve-host/README.md` 装好受限的宿主 wrapper；控制机（macOS 或 Linux）能经 SSH 连到该节点。

配置与凭据只落在本机，不进仓库：

```bash
mkdir -p ~/.config/pve-ci && chmod 700 ~/.config/pve-ci
$EDITOR ~/.config/pve-ci/default.json   # 集群地址、token、模板 VMID 等；权限 0600
```

拿示例项目试跑：

```bash
dist/pve-ci preflight --json --ci-file examples/hello-win/ci.json
dist/pve-ci run --json --ci-file examples/hello-win/ci.json
```

`preflight` 直连宿主执行动词，所以只在 v1 本地流程里可用：server 部署把动词开在控制器到宿主的
`pve-ci@host` 强制命令通道上，在工作站跑 preflight 只会 exit 40 并报 `pvesh-get: command not found`。
v1 的 `pve-ci status` / `logs` / `spare` / `supervisor` 读的都是本机账本，server 模式下别拿它们
判断服务端现状（见「server 模式（v3）」）。`run` 的 stdout 只有一帧最终 verdict JSON（进度在 stderr），
退出码与 `failureClass` 一一对应。

## 许可证

[Apache-2.0](LICENSE)。
