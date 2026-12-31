# pve-ci

![ci](https://img.shields.io/github/actions/workflow/status/MisonL/pve-ci/ci.yml?branch=main)
![release](https://img.shields.io/github/v/release/MisonL/pve-ci)
![license](https://img.shields.io/github/license/MisonL/pve-ci)
![go](https://img.shields.io/github/go-mod/go-version/MisonL/pve-ci)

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

发布产物挂在 GitHub Releases：`pve-ci-<version>-{darwin,linux}-{amd64,arm64}` 四份自包含二进制
（`CGO_ENABLED=0` 静态构建，无运行时依赖）与 `SHA256SUMS`。取本机那一份，先验再装：

```sh
sha256sum -c SHA256SUMS      # macOS 没有 sha256sum 时用：shasum -a 256 -c SHA256SUMS
install -m 0755 pve-ci-<version>-<os>-<arch> /usr/local/bin/pve-ci
pve-ci --version             # 形如：0.1.2 (contract 3, commit 1a2b3c4)
```

从 `v0.1.1` 起每份二进制还带 SLSA build provenance（发布流水线用 OIDC 签发，不额外发签名文件），
所以除了"字节没坏"还能问"是谁建的"：

```sh
gh attestation verify ./pve-ci-<version>-<os>-<arch> --repo MisonL/pve-ci \
  --signer-workflow MisonL/pve-ci/.github/workflows/release.yml --deny-self-hosted-runners
```

它证明到哪一步、证不到哪一步写在 `SECURITY.md`「构建溯源」——别把它读成可信构建或密闭构建。

从源码或经 module proxy 装（Go 1.27+）：

```sh
make build                                                  # 仓库内构建，产出 dist/pve-ci；make dist 出上面四个平台
go install github.com/MisonL/pve-ci/cmd/pve-ci@v0.1.3        # 钉版本；别用 @latest——契约位一变 skill check 就拒配
```

`go install` 不经过 Makefile：版本号从 Go 构建信息取、没有 `vcs.revision`，所以 `--version` 不带 commit；
它也不在 Release 校验与 attestation 的覆盖范围内（那四份附件才是），要溯源就按源码构建比对字节。

给 agent 用还要装 skill，而 **skill 只随仓库分发**（Release 的二进制里没有 `skill/`）：找不到源时 `pve-ci skill install` 退 30 并给出 clone 或 `--source` 两条路，见 `docs/usage.md` §4。

一期不提供 Windows 二进制：状态锁用 POSIX `flock`（`internal/lock`、`internal/source`、
`internal/pipeline`）。被回归的 Windows 是 guest 与构建机，它们不需要这个 CLI。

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

`run wait` 的 stdout 是一帧 verdict JSON（进度在 stderr），退出码即结论。真机一次通过长这样：

```jsonc
{"schemaVersion":2,"runId":"20261225T004558-hellowin-ce508eac","status":"passed",
 "steps":[{"id":"net-gateway","state":"passed","durationMs":6105,"exitCode":0},
          {"id":"egress-blocked","state":"passed","durationMs":8562,"exitCode":1},
          {"id":"run-exe","state":"passed","durationMs":28597,"assertsPassed":2}],
 "cleanup":{"destroyed":true,"isoDeleted":true},"checks":{"preChecks":true,"teardown":true}}  // 退出码 0
```

`egress-blocked` 的 `exitCode: 1` 是被拦下的那条出站命令本身——步骤判 `passed`，正因为"出不去"才对。
`steps` 里有哪些 id 完全由项目那份 `ci.json` 决定：上面是控制器上 `hello-win` 发布的验收变体（含两条
网络断言），`examples/hello-win/ci.json` 只声明 `run-exe`。builtin 步骤不占 `steps`，结论在 `checks`。

新项目怎么建、成员与 PAT 怎么发、每步的验收判据见 [`docs/usage.md`](docs/usage.md)；升级、备份恢复、
告警与容量预期见 [`docs/operations.md`](docs/operations.md)（一期是**串行** lane，一次只跑一个 run）。

### B. 从零部署控制器

clone 本仓库后按 [`deploy/lxc/install.md`](deploy/lxc/install.md) 走；LXC 前置见 `deploy/lxc/README.md`、
宿主受限 wrapper 见 `deploy/pve-host/README.md`、模板 VM 构建见 `scripts/guestbuild/README.md`。

## 命令

server 模式（v3，一期部署形态）常用的动词：

| 命令 | 作用 |
| --- | --- |
| `info` | 服务端握手：版本、契约号、`degraded`（无需凭据，新机器上第一条该跑的命令） |
| `login` / `logout` | 登录取会话（也可用 PAT：`PVE_CI_TOKEN`）/ 吊销当前会话并清本地凭据；`logout --offline` 只清本地（server 不可达时的退路，不吊销服务端会话） |
| `whoami` | 当前凭据的身份与 PAT 作用域（审计只记 actor，共用凭据时用它确认"我是谁"） |
| `project create\|list\|delete`、`project member list\|add\|remove` | 项目与成员角色（`list` 只回调用方可见的项目；`delete` 不可逆，需 `--yes --confirm <同一个项目号>`） |
| `user add\|list\|disable\|enable\|password`、`passwd` | 账号管理（需 org 管理员）/ 自助改口令（成功后该账号全部会话与 PAT 立即吊销） |
| `token create\|list\|revoke --project <p>` | 项目 PAT：`create --out <文件>` 把明文写进 0600 文件、stdout 只留 id |
| `config publish\|list --project <p>` | 发布 ci.json / 列已发布配置的 sha（倒序，第一条即生效配置；runner 也能读，配置原文需 publish_config） |
| `snapshot upload --project <p>` | 上传源码快照（stdin 或 `--file`） |
| `run submit\|wait\|get\|list\|logs\|events\|artifacts\|cancel` | 提交与读结论；`run list` 默认最近 50 条，翻页配 `--limit`/`--offset` |
| `cluster add` / `clusters` / `capacity` | 注册集群、集群清单（两者仅 org 管理员）/ 各集群 VM 水位 |
| `watch` | 健康巡检：查 `/readyz` 与备份集新鲜度，异常退 20 并按 `PVE_CI_ALERT_CMD` 投递去重后的告警 |
| `alert-send` | 告警投递器（stdin 收 watch 的 JSON）：`--format json\|wecom`，目标只从 `--url-file` 的 0600 文件读，故意没有 `--url` |
| `audit` | 读服务端审计流水（需 read_audit） |
| `skill install\|where\|check` | 装 agent skill。**skill 只随仓库分发**：发布二进制里没有，先 clone 或用 `--source <skill 目录>`；找不到源时这三条失败关闭（30/30/1） |
| `server` | 启动 server（`migrate` 子命令做版本化结构迁移） |
| `reap` / `vm destroy --vmid <9xx>` | 回收泄漏 VM/锁（`--execute` 有角色门禁）/ 单台 9xx VM 的销毁预览 |

v1 本地流程的动词（`run --local`、`status`、`logs`、`preflight`、`spare`、`supervisor`、
`precheck-wrapper`、`template verify`）见 [`docs/v1-legacy.md`](docs/v1-legacy.md)——那条路已退休，
在 server 部署上会被失败关闭，新的部署不要走它。

## server 模式要点

三条最常踩的口径，完整手册在 [`docs/usage.md`](docs/usage.md)：

- `--config-sha` 取 `pve-ci config list --project <p>` 的**第一条**。`config publish` 输出的第二个
  sha 是本地文件哈希，服务端不认，填进去必然 `config_invalid`。
- `run list --project <名字>` 对**不存在的项目同样回空数组、退出码 0**。项目名一律先 `project list` 核对，
  别把"名字打错"读成"没有跑过"。
- 一期 worker 串行（`maxParallel = 1`）：同一时刻只跑一个 run，其余排队，排队超时判
  `queue_refused`（退出码 22）。实测耗时与吞吐口径见 [`docs/operations.md`](docs/operations.md) §3。

服务端默认自签证书：`--cacert <server-ca.pem>` 或 `PVE_CI_CACERT`，否则只有
`x509: certificate signed by unknown authority`。只读 Web UI 在 `https://<host>:8165/`
（登录页 `/login`，没有任何写入口）。退出码与 `failureClass` 的码表在
`skill/references/errors.md`，面向使用者的读法见 `docs/usage.md` §5。

## 项目配置

一个项目一份 `ci.json`，描述构建步骤、guest 步骤、VM 规格与断言。示例是 [`examples/hello-win/`](examples/hello-win)：一个只能在 Windows 上构建的十几行 Go 程序，用 `RtlGetVersion` 读真实内核版本；构建产物由 `peSubsystem` 守卫确认为 PE32+ 控制台程序，再在 guest 里跑一遍并断言输出。核心不绑定任何具体项目：`ci.json` 从目标仓库或 `examples/` 传入，`run` 的 ID 由项目名派生。仓库里没有真实项目名、内网地址或凭据。

## 仓库结构

```
cmd/pve-ci/          CLI 入口与各子命令
internal/pipeline/   流水线编排、裁决、租约、reap
internal/pvetransport/ PVE API 与受限主机通道（含参数白名单）
internal/guestassets/ guest 侧脚本与素材
internal/verdict/    verdict schema；internal/archive/ 归档与脱敏
scripts/guest/       guest 内执行的 PowerShell 步骤
scripts/guestbuild/  模板构建期脚本（构建 runbook 见 scripts/guestbuild/README.md）
deploy/              systemd/launchd/cron、LXC 部署单元、告警巡检与夜间回归 timer
skill/               随仓库分发的 agent skill
examples/            示例项目（Windows 专属小程序 + ci.json）
docs/                文档地图（README.md）、使用者（usage.md）、运维（operations.md）、v1 遗留
```

## 状态

- v3 一期已实现，并在真机（PVE + LXC 控制器 + Windows 构建机）完成全链路验收：正向、负向矩阵、崩溃接管、备份恢复、升级回滚；2026-12-24 多轮全维度复评 P0–P3 清零。设计与计划见 `docs/superpowers/`，验收记录与残余风险见 `deploy/lxc/acceptance-phase1.md` §6–§7 与 `docs/operations.md` §6。
- v1（CLI + 单机账本 + 调度链）也在真机跑通过端到端，现已退休，见文末附录。
- 发布：`v0.1.0` 起 Releases 提供各平台二进制与 `SHA256SUMS`，`v0.1.1` 起再加 SLSA build provenance（推 `v*` tag 触发 `.github/workflows/release.yml`，先 draft、回读校验通过才 publish）。

## 约定

- 不提供绕过 CLI 直接 `ssh`/`qm`/`pvesh` 的路径：所有 PVE 调用都经过参数白名单校验；也不提供
  "改断言/改账本/跳步"的旗标。失败就是失败。
- 归档默认脱敏：主机地址、MAC、SID、token、口令不会原样落盘或回显。变更记录见 [`CHANGELOG.md`](CHANGELOG.md)。

## 附录：v1 本地流程（已退休）

v1 是控制机上直接放 `ci.json` + JSONL 账本、CLI 经 SSH 直连 PVE 宿主的旧形态，新部署一律走 server 模式。
还在跑 v1 的机器（macOS launchd/scheduler 资产、`preflight` 为何在工作站必然 exit 40、v1 动词一览）
见 [`docs/v1-legacy.md`](docs/v1-legacy.md)。

## 许可证

[Apache-2.0](LICENSE)。
