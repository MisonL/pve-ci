# pve-ci v3 架构设计：团队协作、多 agent、多 CI 实例、多 PVE 资源

日期：2026-12-15
状态：draft v3.2（2026-12-15 轻量默认部署修订），待评审。本文只做架构设计，不进入实现。
前序：v1/v2.3（已实施并合并 main；其设计文档含内部环境细节，未随本仓库公开）

2026-12-15 用户拍板（本版据此修订）：

- PVE 侧允许建 API token、专用用户/池/角色；不再强求“零 PVE 改动”。受限主机通道仍保留，作为少数需要宿主命令的补充。
- 身份源一期用本地账号（bootstrap 管理员 + 邀请账号），后续再接 OIDC/企业微信等外部源；认证做成可插拔 provider，角色与权限不绑死在本地实现上。
- 多集群、多用户、多 agent、多权限、角色管理在本文完整设计，但实施排到二期/三期；一期不为了“先跑起来”把接口或数据模型做窄。
- 当前没有多余 PVE 做多集群真机测试；多集群逻辑先用 fake transport/集群模拟器覆盖，后续有 PVE 时补真机验收。
- 用户再次拍板（2026-12-15）：不要为了“团队/多集群”一上来就上重组件；默认形态要轻，能直接部署在 PVE 里的 LXC、Linux VM 或 PVE 裸机；复杂能力（独立 worker、Postgres/对象存储/HA、审批、通知等）做扩展预留，后续有需要再开。各种规模都要能支持：轻量默认与纵向扩展 profile 用同一套 API/数据模型。
- 审批、通知、敏感集群双人审批等“暂时不做”，默认关闭/可选；不阻塞一期。
- 2026-12-16 用户确认：一期部署落点用 **PVE LXC**；一期用 Windows 专属示例项目 hello-win 走 **Windows CI 构建实例**验证构建后端，实例未就绪则暂缓全链路验收；一期 PVE 访问用受限主机通道（见 §16.2），API token 排二期；日志抓重点并自动轮转；一期只接 hello-win 一个项目验证全链路。
- 2026-12-16 实际环境复核：Windows CI 实例是现有共享开发机 **<build-host>（<build-host>:8165，6 vCPU/10 GiB）**。构建机支持两种模式：`lan`（默认，共享开发机/局域网可达，允许远程 SSH/RDP 登录，防火墙默认关闭，可切 allowlist）和 `nat`（专用 build runner，独立网段；远程登录可经管理口/端口映射按需开放）。两种模式的防火墙默认都关闭；一期 hello-win 用 `lan` + 防火墙关闭；构建用专用 SSH key、每轮独立目录、无 PVE 凭据、串行执行。测试 VM 单独走隔离 NAT（`vmbr-ci`/`198.51.100.0/24`，默认无出站）；一期单集群并发按 hello-win 实际 `maxParallel=1`，两个 agent 并发提交时合并/排队；一期补 TLS、bootstrap 管理员/PAT、客户端源码快照上传。Windows 构建冷启动约 7 分钟、热构建约 1 分钟，构建超时按 20 分钟配置。

---

## 0. 一页结论

v1 是“一台 Mac 上的单进程 CLI”：一个控制器、一个 PVE、单写者、`maxParallel=1`，状态在本地 JSONL 和文件锁里。它把“结论可信”这件事做扎实了，但形态上是单人单机的。

v3 逻辑上分接入层、控制面、执行面、资源面，但**默认部署是一个二进制、单进程**：内嵌 HTTP/UI、SQLite、本地目录、调度器、构建和 worker，不需要 Postgres、对象存储、Kubernetes 或独立 worker 主机。规模或隔离要求上来后，再把 worker、状态库、对象存储、认证拆成独立组件；API 和数据模型不变。

```
人 / agent / CI 系统
        |
        v
接入层：HTTP API、CLI、skill、Web 控制台
        |
        v
pve-ci server（默认单进程，可跑在 PVE LXC / Linux VM / PVE 裸机）
  认证 / 项目 / 队列 / 放置 / 调度 / 缓存 / 审计 / 构建编排
        |
        +-- 内嵌 worker（默认，直接管理一个或多个 PVE 集群）
        +-- 远程 worker（扩展：每集群一个，active/standby）
        |
        +-- SQLite + 本地归档目录（默认）
        +-- Postgres + 对象存储（扩展：大规模/多副本）
        |
        +--> PVE 集群 A / B / ...（一期受限主机通道；二期 API token）
```

三条边界在单进程里也成立：

- 默认由同一进程里的 worker 模块持有 PVE 凭据；控制面 API 不暴露凭据，拆分后凭据只留在独立 worker。
- worker 不接受任意 shell 命令，只接受经过 schema 校验的 run 规格；v1 的命令模板白名单继续有效。
- 构建默认在控制器主机/容器内执行，不接触 PVE 凭据；拆分后构建 runner 单独部署，隔离更强。

默认单机模式就是同一个二进制：`pve-ci server` 用 SQLite + 本地目录跑控制面、worker 和内嵌调度；接口与扩展 profile 一致，不形成两套语义。v1 的 `--local` CLI 继续保留。

v1 的可信机制不降级：两阶段 verdict、nonce/机器指纹/运行期见证、三段哈希对账、销毁证明、所有权标记、写前账本、身份闭合、缓存单调序、分级 reaper，全部保留。v3 只改变“谁在什么地方、以什么并发和权限”执行它们。

---

## 1. 目标、非目标、反目标

### 1.1 目标

1. **团队协作**：多用户、多项目、项目级权限、配额、审计、通知、共享历史与缓存；破坏性操作有角色门槛。
2. **多 agent**：N 个 agent（Claude/Codex/dsh/自研）通过同一 API 并发提交、查询、取消；幂等重试安全；支持异步、长轮询、SSE、webhook。
3. **多 CI 实例**：控制面可横向扩副本；worker 可按集群/网络区域部署；同一集群可跑多个 run；worker 故障不重复执行、可收尾回收；调度器可 HA。
4. **多 PVE 资源**：多集群、多节点、多存储、多模板版本；按能力、容量、故障域、维护窗口做放置；模板与结果缓存有明确兼容边界。
5. **组合场景**：项目 x 源码版本 x 集群 x 模板版本 x 构建环境 x 参数 x 优先级 x 触发方式；矩阵运行有可聚合的父子语义。
6. **边界条件明确**：每个失败、并发、分区、配额、升级、恢复场景都有指定行为和证据要求。

### 1.2 非目标

- 完整 Git 平台集成（PR 状态回写、合并门禁）；v3 只做 webhook 触发和结果回传的可选适配。
- 多地域 active-active、跨组织 SaaS；先做单组织内多集群。
- 真实 GUI 可见性测试；沿用 v1 的 Session 0 窗口存活探测。
- 允许用户自带任意 PVE 地址和凭据；只支持注册过的集群。
- 替代 PVE 自身的备份、HA、监控体系。
- 强制 Kubernetes；K8s 只是可选部署形态。
- 模板的自动创建/刷新：v3 只做模板注册、验证、发布、淘汰；装机与 sysprep 仍走 v1 的 runbook。
- Windows 11 之外的 guest OS 抽象：v3 执行引擎仍是 Windows-only；Linux/Win10/Server 等 guest 是后续独立工程。
- MCP server 不是 v3 交付物：agent 入口是 CLI、skill 和 HTTP API，MCP 作为后续适配。
- 一期不把 hello-win 的构建迁到 Linux：使用已搭建的 Windows CI 实例；实例未就绪则暂缓该项目的全链路验收。
- v1 历史与缓存的强制迁移：v3 可空历史启动；需要连续浏览时另做一次性导入工具。

### 1.3 反目标（出现即判设计失败）

- 为了吞吐放宽 verdict：缺 attestation、缺 teardown 证明、缺哈希对账仍判绿。
- 测试失败自动重跑洗绿；把 flaky 重试当修复。
- 控制面直接 `ssh root@PVE` 或持有集群 root 私钥。
- 没有所有权证据就 destroy；跨 VMID 段、跨集群误删。
- 缓存跨不兼容环境复用；旧绿覆盖新红。
- agent 绕过配额、权限或断言校验。
- 控制面/账本不可写时静默降级为“先跑再说”。
- 多 worker 同时操作同一集群却没有 leader/fencing。

---

## 2. v1 现状与必须保留的机制

| 维度 | v1 | 对 v3 的含义 |
|---|---|---|
| 控制器 | Mac 上单个 `pve-ci` 进程 | 改为控制面 + worker；CLI 保留本地模式 |
| PVE | 单节点 `pve-node-1`，单模板 899 | 多集群注册、每集群模板版本与能力描述 |
| 状态 | 本地 `ledger.jsonl`、`cache.jsonl`、文件锁、归档目录 | 默认 SQLite + 本地事件日志 + 本地 WAL；扩展 profile 用 Postgres/对象存储 |
| 并发 | `maxParallel=1`，同输入合并 | 每集群多槽位；全局队列 + 公平调度 |
| 传输 | root SSH + 固定命令模板 | 一期受限主机通道（root wrapper + 命令模板）；二期 PVE API token |
| 调度 | launchd/cron + supervisor tick | 默认进程内调度；扩展 profile 支持多副本/HA；cron/launchd 仍可调用 |
| 身份 | preKey/fullKey/identity，含源码、ci.json、模板、构建环境 | 增加环境指纹与配置版本；跨集群缓存有明确边界 |
| 可信 | 两阶段 verdict、nonce、三段哈希、销毁证明、HMAC 标记、写前账本 | 原样保留，作为 worker 的执行契约 |
| 复用 | 结果缓存 + warm spare + 请求合并 | 共享缓存索引；每集群 spare 池；合并语义扩展 |

**不可谈判的不变量**（v3 继续作为验收项）：

1. 绿色必须同时满足：步骤退出码与断言、运行期见证、三段哈希、teardown 证明、无禁止信号。
2. 任何 PVE 写操作前先写意图；意图不可持久化时不得执行破坏性操作。
3. destroy 只作用于本集群 CI 段内、带有效所有权标记、且账本/分配表能对上的 VM。
4. 缓存命中只接受“封存完成、产物内容寻址存在、序列不旧于最新失败”的记录。
5. 测试失败不自动重试；基础设施失败按预算重试；两类永不混判。
6. 候选绿在 teardown 完成前一律不算数。

---

## 3. 规模假设与术语

设计按以下量级做取舍，超出时按“控制面按组织分片”扩展，不改变单集群语义：

- 一期：1 个集群、少量用户/项目、单控制面；二期起：2–10 个集群、10–100 用户、5–50 项目、5–50 个 agent/服务账号。
- PVE 集群 2–10，每集群 1–4 节点；模板版本每集群 1–3 个活跃。
- 每天 200–2000 个 run；每集群并发 2–8；单 run 5–130 分钟。
- 归档 1–50 TB（默认本地盘/共享卷，扩展对象存储）；归档保留 30–90 天。

术语：

- **项目（project）**：权限、配额、缓存、通知、保留策略的边界；对应一个仓库/一组 ci 配置。
- **集群（cluster）**：一个 PVE 集群（可多节点），有独立的凭据、VMID 段、存储、模板、网络与维护窗口。
- **worker**：部署在集群旁边、持有该集群凭据的执行进程；每集群一个 active leader，可 standby。
- **build runner**：只做源码获取、构建、产物上传的沙箱；不持有 PVE 凭据。
- **run**：一次逻辑请求；**attempt**：run 在一个集群上的一次执行；**variant**：矩阵运行的一个子 run。
- **lease/epoch**：租约与单调 fencing 号；旧 epoch 的写入一律拒绝。
- **环境指纹（envFingerprint）**：模板摘要、PVE/QEMU 版本、机器类型、CPU 型号、VM 配置的闭合哈希；构建镜像/工具链另由 buildEnv 表示。两者共同决定缓存兼容边界。

---

## 4. 方案比较

### 方案 A：单机控制器扩展

一个进程直连所有 PVE，SQLite/本地文件做状态，内置队列与调度。

- 优点：组件最少，部署最简单，接近 v1，迁移成本低。
- 缺点：单点；控制面与 PVE 凭据耦合；跨网络区域 SSH；多集群容量与故障域难隔离；HA 只能靠外部重启；不适合多团队。

适用：≤3 个集群、≤10 个用户、可以接受单点。

### 方案 B：控制面 + 集群 worker（逻辑分层，默认可单进程）

控制面负责身份、项目、队列、放置、缓存索引、审计、调度和 UI；worker 负责某个集群的 PVE 操作与本地容量。

- 优点：边界清楚，后续可以拆成独立进程；容量与故障域按集群隔离；控制面可横向扩；worker 可独立升级/排空。
- 缺点：若一开始就拆开部署，会多出 Postgres、对象存储、worker 主机与 mTLS 的运维成本。
- 方案 B 的默认形态是 **单进程内嵌 worker**：先用最轻的方式获得同样的模块边界；只有需要多副本、跨主机隔离或独立扩容时，才拆成独立 worker。拆分是部署选择，不是重写。

### 方案 C：Kubernetes 原生

用 CRD 表示 run/cluster/template，Job 跑 worker，控制器做 reconcile。

- 优点：如果团队已有 K8s，部署与观测统一；滚动升级容易。
- 缺点：PVE 不是 K8s 资源，仍要写自定义 operator；Windows VM 生命周期与 K8s Job 语义不匹配；引入一整套 K8s 运维面。
- 结论：作为方案 B 的可选部署形态，不作为架构前提。

### 推荐

**采用 B 的模块边界，默认按单进程部署**。一个二进制 + SQLite + 本地归档目录就能跑在 PVE 的 LXC/Linux VM/裸机上；Postgres、对象存储、远程 worker、HA 都是同一 API 下的纵向扩展 profile。这样小团队不被重组件拖累，规模上来也不用换架构。

---

## 5. 总体架构

```
                  +--------------------------------------+
 人 / agent / CI ->| 接入层：API / SSE / Webhook / UI     |
                  |        CLI / skill                   |
                  +------------------+-------------------+
                                     |
     +-------------------------------v-------------------------------+
     | pve-ci server（默认单进程；LXC / Linux VM / PVE 裸机）          |
     | 认证与角色 / 项目 / 队列 / 放置 / 调度 / 缓存 / 审计            |
     | 构建编排（默认本机/容器；可拆 build runner）                    |
     | worker（默认内嵌；可拆远程 worker，每集群 active/standby）      |
     +----------------+--------------------------+-------------------+
                      |                          |
        SQLite + 本地归档（默认）          Postgres + 对象存储（扩展）
                      |
                      +--> PVE 集群 A / B / ...（一期受限主机通道；二期 API token）
```

数据流：

1. 提交：agent 上传/指向源码快照与 ci 配置，服务做认证、项目权限、配额、schema 校验，计算 preKey，落 `run`。
2. 构建：默认在本机沙箱构建；扩展模式把 build job 租给 build runner；产物按 sha256 存本地/对象存储；记 fullKey。
3. 放置：按项目策略、模板兼容、集群容量、维护窗口、缓存局部性选集群与节点；默认由内嵌 worker 直接执行，扩展模式向远程 worker 发租约。
4. 执行：worker 分配 VMID、准备 ISO、克隆、启动、QGA 见证、跑步骤；事件写本地 WAL + SQLite/控制面。
5. 判定：worker 产出候选 verdict；teardown 并证明销毁；归档封存；更新缓存。
6. 回收：worker 本地 reaper 按所有权证据回收；扩展模式由控制面 reconciler 处理失去心跳的 run 和租约。

关键边界：

- 控制面 API 永不接触 PVE 凭据；默认由同进程的 worker 模块持有，拆分后只留在独立 worker。
- worker 永不接受自由命令；构建默认在控制器主机/容器内执行，不接触 PVE 凭据。

---

## 6. 组件职责

### 6.1 接入层

- REST API：提交、查询、取消、日志/事件流、产物下载、项目/集群/模板/容量/审计查询。
- CLI（一期已实现）：`pve-ci login/logout/user/project/cluster/clusters/capacity/config/snapshot/token/server`，远程 run 子命令 `pve-ci run submit|wait|logs|events|artifacts|cancel|list|get`，以及 `run`/`status`/`logs`/`reap`/`vm destroy`/`preflight`/`precheck-wrapper`/`template verify`/`spare`/`supervisor`/`audit`/`skill`；`--local` 保留 v1 行为。§14 的 `schedule` 管理命令属调度器阶段，一期未实现（一期由外部 cron/scheduler 触发 `POST /v1/runs`）。
- skill：把 API 包装成 agent 可用的动作；输出协议沿用 v1 的 `action/errorKind/retryable/nextAction`。MCP server 是后续适配，不是 v3 交付物。
- Web 控制台：只读为主 + 受控操作；见 §12。

### 6.2 控制面

- 认证：一期为本地账号 provider（bootstrap 管理员 + 邀请账号，密码哈希、失败锁定、管理员重置），通过 `AuthProvider` 接口隔离；二期接 OIDC/企业微信，不改角色与权限模型。PAT/服务账号（agent）、mTLS（worker）同期保留。
- 授权：项目成员角色 + token scopes；破坏性操作单独权限。
- 项目与配额：并发、每日 run 数、VM 分钟、构建分钟、存储。
- 队列与放置：全局队列、每集群队列、优先级、公平份额、预留槽。
- 调度器：cron 定义、错过策略、时区、抖动、维护窗口。
- 缓存索引：preKey/fullKey、构建缓存、结果缓存、GC。
- 事件与审计：append-only 事件、审计日志、通知。
- 状态机：run/attempt 的 CAS 迁移；租约与 fencing。
- 不直接操作 PVE；不保存 PVE 凭据明文。

### 6.3 集群 worker

- 默认是 `pve-ci server` 进程内的模块；需要独立主机/独立扩容时再拆成远程 worker。默认单 worker 可管理多个集群，按集群隔离容量、VMID、模板和锁。
- 集群注册与能力上报：PVE 版本、节点、存储、模板、VMID 空闲、thin 水位、DHCP 池、维护状态。
- 集群 leader 租约：默认单进程内就是本地互斥；拆成远程 worker 后，同一集群只有一个 active worker 执行 PVE 写操作，standby 热备。
- VMID 分配：默认本地分配表 + 唯一约束；远程/多进程模式从控制面租块，本地记账；销毁证明后归还；保留现场与 spare 继续占号。
- 模板管理：校验摘要、缓存模板元数据、拒绝漂移；模板发布由单独的受控流程做。
- 执行引擎：复用 v1 pipeline（clone/start/QGA/steps/verdict/teardown/archive），替换 transport 与 journal。
- 本地 WAL：每个 PVE 写前落盘意图；默认直接写 SQLite/本地事件日志；远程模式批量同步控制面；断网可续。
- 本地 reaper：按 HMAC 标记、账本、PVE 实况三级证据回收；控制面只发“请对账”，不直接销毁。
- 容量门禁：thin 水位、VMID、DHCP、备份窗口、维护模式；每次 clone 前复核。
- 产物/日志上传：默认写本地归档目录；扩展模式用对象存储预签名 URL；校验 sha256；失败重试。

### 6.4 构建 runner

- 构建后端做成 `BuildBackend` 接口，一期支持三种：`local`（控制器主机）、`windows-ci`（已搭建的 Windows CI 实例）、`linux-container`（后续可选）。一期用 hello-win 走 `windows-ci`（它的构建只要 Go，但仍必须经构建后端，避免把构建塞回控制器）。
- 一期实例：现有 **<build-host>**（`<build-host>:8165`，共享开发机），6 vCPU/10 GiB；已装 Go、Git Bash、Python、`shasum`。后端必须显式设置 PATH（至少含 Git Bash 的 `/usr/bin` 与 `core_perl`、构建工具目录），不能依赖交互式会话的 PATH。冷构建与热构建耗时按项目实测，超时统一按 20 分钟配置。
- `windows-ci` 形态：控制器把源码快照和构建参数送进去，实例在**每轮独立工作目录**（`C:\ci\runs\<runId>`）里构建，产物回传后做哈希校验。工作目录用完清理，不跨轮复用；实例不持有 PVE 凭据。共享开发机只串行跑构建步骤，不并发；构建超时 20 分钟。控制器用专用 SSH key（不复用开发者私钥），构建账号是专用非管理员账户，公钥放该账户的 `%USERPROFILE%\.ssh\authorized_keys` 并收紧 ACL（`administrators_authorized_keys` 只对 Administrators 组成员生效，非管理员账户用它登录不成立）。构建机网络模式可配置：`lan`（默认，局域网可达，允许远程 SSH/RDP 登录，防火墙默认关闭，可切 allowlist）或 `nat`（专用 runner，独立网段；远程登录可经管理口/端口映射按需开放）。两种模式防火墙默认都关闭；一期 hello-win 用 `lan` + 防火墙关闭；残余风险记录在验收文档，专用 runner 按需切换。
- 实例未就绪时：hello-win 的构建接入和全链路验收暂缓，不为了赶进度把构建强行改到 Linux；控制面/队列/权限等用 fake transport 和离线测试验证，不临时接入第二个项目，也不算 hello-win 全链路通过。
- 默认在控制器主机执行构建（或按项目用本机容器）；需要隔离/扩容时再拆独立 build runner 池。
- hello-win 仓库没有远端：一期源码由客户端 CLI 打包工作树快照（含 `.git` 与 `testdata/`，排除 `bin/`、大二进制和已知密钥）并经 `POST /v1/source-snapshots` 上传；服务端按 sha256 存 `sources/<sha>/`，不依赖 git clone。专用 build runner 才用受控 git clone + 只读 deploy key。
- 在项目构建镜像/沙箱里执行 build 命令；无 PVE 凭据；网络出口按项目策略收紧。
- 产物清单、哈希、manifest 写入本地/对象存储；构建环境指纹写入 fullKey。
- 构建失败与基础设施失败分开：编译/守卫失败不重试；工具链/网络失败可按预算重试。
- 可按项目配置资源上限与超时；产物大小上限。Windows CI 实例的清理/重启策略单独记录，构建前后各校验一次工作目录为空。

### 6.5 数据存储

- 默认 SQLite（WAL 模式）+ 本地目录：项目、run、attempt、事件、租约、VMID 分配、缓存索引、调度、配额、审计、源码快照、产物、归档都在一个状态目录里；备份就是停服/热备复制 DB + 归档目录。
- 扩展 profile：Postgres 替换元数据/事件/租约/分配；对象存储替换本地归档与产物，布局 `sources/<sha>/`、`products/<sha>/`、`runs/<project>/<date>/<runId>/`。
- 密钥管理：默认用本机 0600 文件/系统 keyring 保存 PVE API token、构建密钥、webhook 签名密钥；扩展接外部 KMS/Vault。控制面 API 不返回凭据明文。
- 存储/队列/认证都走接口：`StateStore`、`BlobStore`、`AuthProvider`、`Worker`；SQLite→Postgres、本地目录→对象存储、内嵌 worker→远程 worker 是配置切换，不是重写。

---

## 7. 领域模型与状态机

### 7.1 主要对象

| 对象 | 关键字段 | 说明 |
|---|---|---|
| project | id, slug, repo, default_branch, ci_config_version, quotas, retention | 权限与配额边界 |
| ci_config | project_id, version, raw, sha, schema_version, published_by, published_at, status | 服务模式的权威配置；发布后 run 只能引用它 |
| user | id, subject, display_name, auth_provider, status | 本地/外部身份统一主体 |
| role | id, name, actions[], custom | 固定角色或自定义角色（三期） |
| project_member | project_id, subject, role | viewer/runner/maintainer/project admin/auditor |
| approval | id, action, target, requester, approver, state, expires_at | 破坏性操作审批 |
| token | id, subject, project_id, scopes, hash, expires_at | agent/CLI 凭据；明文只出现一次 |
| cluster | id, name, transport, nodes, storage, vmid_range, templates, capacity, state | 一个 PVE 集群 |
| cluster_credential | cluster_id, kind(api/ssh), secret_ref, fingerprint, rotated_at | 控制面只存引用；明文只在 worker 侧密钥管理 |
| template_version | cluster_id, vmid, name, digest, os_build, machine_type, status, verified_at | 模板版本与兼容性 |
| run | id, project_id, actor, idempotency_key, source_digest, config_sha, pre_key, full_key, env_fingerprint, flags, priority, state, placement, deadline, parent_id, variant | 逻辑请求；矩阵子 run 带 parent_id/variant |
| run_attempt | id, run_id, attempt_no, cluster_id, worker_id, vmid, state, failure_class, timings, attestation | 单次执行 |
| event | run_id, epoch, seq, ts, type, payload | append-only；审计与恢复 |
| lease | kind(run/build/vm/cluster), resource_id, owner, epoch, expires_at | 租约与 fencing |
| vm_allocation | cluster_id, vmid, run_id, kind(run/spare/retained), state, epoch | 唯一约束防重复分配 |
| artifact | run_id, kind, sha256, size, uri, sealed | 归档与产物 |
| cache_entry | project_id, full_key, env_fingerprint, run_id, seq, status, products_sha, expires_at | 结果缓存 |
| schedule | project_id, cluster_selector, cron, timezone, missed_policy, next_fire_at | 调度 |
| quota | subject/project, limits, used | 并发/每日/分钟/存储 |
| alert | kind, severity, dedup_key, state, run_id, cluster_id | 告警去重与投递 |
| audit_log | ts, actor, action, target, request_id, payload_hash | 不可变审计 |

### 7.2 状态机

```
submitted
  -> validating
  -> queued                 （等待构建槽/集群槽）
  -> building               （可跳过：构建缓存命中）
  -> staged                 （产物与 ISO 已组装并本地校验，尚未上传集群）
  -> placed                 （集群/节点/模板已选）
  -> vm_leased              （VMID 已分配）
  -> booting                （clone/start/QGA/见证/prechecks）
  -> running                （步骤链）
  -> collecting
  -> verdict_candidate
  -> tearing_down
  -> archiving
  -> done                   （passed | failed | no_change | cancelled | aborted | lost）
```

- `staged` 在结果缓存命中时可直接进入 `done(no_change)`；构建缓存命中时 `queued` 可直接进入 `staged`。

- `run.state` 是逻辑状态；`attempt.state` 是单集群执行状态。重试产生新 attempt，run 回到 `queued` 或 `placed`。
- 终态不可逆；终态后到达的事件只进审计，不改状态。
- 每次迁移 CAS：`UPDATE ... WHERE state = expected AND epoch = current`；失败则重新读状态。
- 事件按 `(run_id, epoch, seq)` 唯一；worker 重发幂等；缺口触发对账。
- 任何“已发送、响应丢失、进程死亡、PVE 重启”记为 `unknown`，不判绿、不判失败、不自动缓存；由 reconcile 收敛。

### 7.3 ID 与幂等

- run ID：`<UTC 时间 15 位>-<project slug>-<4 位小写随机>`。slug 段沿用 v1 `[a-z0-9]+`：**project slug 里的连字符在 runID 中省略**（`hello-win` → `hellowin`），否则 `ValidRunID` 与孤儿 ISO 正则都不匹配；其余格式一期不改（ULID 变体留到二期，届时必须同时改白名单与回收正则）。
- 提交幂等键：`Idempotency-Key` + actor + project；同键同 body 返回同一 run；同键不同 body 返回 409。
- 调度触发幂等键：`schedule:<id>:<fire_time_utc>`；HA 下重复触发只产生一个 run。
- 重试：同一 run 的新 attempt 用 `(run_id, attempt_no)` 唯一；attempt 预算与失败类别绑定。

---

## 8. 请求生命周期

1. **提交**：agent/用户调用 `POST /v1/runs`，带项目、源码引用或快照、已发布的 ci 配置版本、参数、优先级、幂等键。
2. **认证与授权**：token scope、项目成员、配额、集群 allowlist、参数 schema；失败在创建 run 前返回 401/403/429/422。
3. **源码快照**：服务端 clone 或客户端上传工作树快照；计算 `source_digest`；排除密钥与大文件；快照存本地目录（默认）/对象存储（扩展）。服务模式下快照里的 ci.json 不参与执行，执行只认已发布配置。
4. **preKey**：源码摘要 + 已发布 ci 配置原始字节 + pve-ci 契约版本 + guest 资产摘要 + 模板逻辑选择（名称/版本约束，不含解析后的摘要）+ 构建环境指纹（镜像/工具链）；构建前、放置前可算。**一期只有单构建环境与单模板，buildEnv 是常量，preKey 暂不含 buildEnv（只进 fullKey/identity）；二期多构建环境时按本条加入。**
5. **构建缓存**：按 preKey 查产物束；命中则校验产物哈希，跳过构建。
6. **排队**：进入项目/优先级队列；等待构建槽和集群槽；`queueDeadline` 到达则 `queue_refused`。
7. **构建与组装**：build runner 租约；执行 build；产物上传；用控制面固定的 guest 资产组装 staging ISO，校验 manifest/nonce/文件集与哈希；计算 `buildEnv`。
8. **候选解析与结果缓存**：先按模板约束筛出候选集群并解析出具体模板摘要（不预留槽），计算 `envFingerprint` 与 `fullKey`；命中且记录合法则 `no_change`，不占 VM；否则继续。
9. **放置**：过滤兼容集群/节点/模板；评分；预留集群槽；写 `placed`，并固化解析后的模板摘要/CPU/VM 配置。
10. **集群准备**：把已组装的 ISO 上传到目标集群 ISO 存储并做宿主侧哈希；失败不占 VMID。
11. **VM 租约与克隆**：worker 分配 VMID（DB 唯一 + 本地租块），写 `vm_leased`；clone、解除 protection、挂 CD、start。
12. **见证与预检**：QGA 就绪、nonce/MachineGuid/bootId、三段哈希、prechecks；任一失败按类别处理。
13. **步骤**：按 ci.json 依赖图串行/并行执行；每步前写意图；超时走进程树终止协议。
14. **候选 verdict**：断言、退出码、证据完整；写 `verdict_candidate`，但不对外发布。
15. **teardown**：停机、销毁、卷回收证明、ISO 三验证；保留现场按项目策略。
16. **归档与封存**：日志/证据/verdict 写本地归档目录（默认）或对象存储（扩展）；checksums；原子封存；失败则 `archive_pending`，整体不绿。
17. **收尾**：更新缓存（单调 seq）、通知、审计；释放租约与 VMID（保留现场除外）。

每一步的动工前提：上一步的结果已持久化；PVE 写操作前意图已落本地 WAL 并尝试同步控制面。

---

## 9. 多 PVE 资源与放置

### 9.1 集群注册与能力描述

每个集群注册一份能力描述（示例）：

```json
{
  "id": "pve-a",
  "displayName": "研发 PVE A",
  "transport": {"api": "https://pve-a:8006", "hostSSH": "pve-a"},
  "nodes": ["pve-node-1", "pve-node-2"],
  "storage": {"vm": "local-lvm", "iso": "hdd", "shared": false},
  "vmidRange": {"start": 900, "end": 999},
  "templates": [{"name": "win11-26h2", "vmid": 899, "digest": "sha256:...", "machineType": "pc-q35-9.0"}],
  "capacity": {"maxParallel": 4, "maxBuilds": 2, "spareCount": 1, "thinWarn": 70, "thinRefuse": 80, "thinStop": 90},
  "network": {"bridge": "vmbr-ci", "dhcpPool": "198.51.100.0/24", "egressPolicy": "restricted"},
  "windows": {"backup": "Sun 05:00-06:00", "maintenance": null},
  "state": "active"
}
```

能力描述是放置和门禁的唯一来源；worker 心跳持续上报实际值（水位、空闲 VMID、DHCP 租约、模板可用性），控制面缓存并用于准入。

### 9.2 模板版本与兼容性

- 模板是版本化对象：`template_version(cluster, name, digest, os_build, machineType, status, verified_at)`。
- 模板发布是独立受控流程：`template-build` 作业只在管理员批准、专用 worker 上执行；普通 run 不能修改模板。v3 **不自动创建模板**：装机、WU 补丁、sysprep 仍按 v1 的 runbook 人工执行，平台只负责注册、`template verify`、发布/切换、淘汰；自动刷新是后续独立工程。
- 模板摘要进入 `envFingerprint`/`fullKey`/`identity`；`preKey` 只含逻辑选择（名称/版本约束），这样构建缓存可跨集群复用，而结果缓存不会跨不同模板。摘要不符时在 clone 前失败，不自动回退到“差不多”的模板。
- 模板升级采用新旧共存：新版本发布并验证后，项目/调度显式切换；旧版本进入 deprecated，等无引用后删除。
- 跨集群模板：不假设可复制；每个集群独立发布同一逻辑版本，注册表记录各集群 vmid/digest；放置只选“该逻辑版本在目标集群可用”的组合。
- 模板淘汰：有排队/运行中的 run 引用时不允许删除；先阻止新引用，等引用清零。

### 9.3 VMID 分配

- 唯一性由本地分配表/SQLite 唯一约束（默认）或 Postgres `vm_allocation(cluster_id, vmid)`（扩展）保证，不靠“扫一遍空闲”。
- worker 向控制面租一个块（例如 8 个），本地按块分配；每个 VMID 仍单独登记状态（run/spare/retained/released）。
- 租块有 TTL；未使用归还；worker 失联后块过期，控制面在确认 PVE 无对应 VM 后回收。
- destroy 证明（config 消失 + 卷回收核对）后才释放；保留现场和 spare 继续占号。
- VMID 不足时：先回收过期 spare、再排队、最后拒绝；告警。

### 9.4 容量模型

每集群可用并行槽位取以下最小值的保守估计：

```
slots = min(
  内存槽位: (hostMem - reserve - resident) / vmMem,
  CPU 槽位: (hostCPU - reserve) / vmCPU,
  thin 槽位: 按 thin 水位与单 VM 最大写入估算,
  VMID 槽位: 空闲 VMID / 1,
  DHCP 槽位: 可用租约数 - 安全余量,
  ISO 槽位: ISO 存储余量 / 单轮 ISO 大小,
  IO 槽位: 存储时延/带宽的运营上限
)
```

- 构建与 worker 同机部署时，构建的 CPU/内存/磁盘也计入该机预算，不能只按 VM 槽位算。

- `maxParallel` 是运营上限，不能超过 slots；`spareCount` 计入资源占用，`maxParallel + spareCount <= slots`。
- 水位分级：warn 只告警；refuse 停止新建（含重试、spare）；stop 停当前 run 并保留现场；每个 clone 前、每次重试前、spare 预建前、teardown 后都检查。
- 容量是 worker 的权威事实；控制面的槽位预留在 worker 确认前只是“软预留”，确认失败即释放并重排。

### 9.5 放置算法

1. **过滤**：项目 allowlist、集群 active、模板版本可用且摘要匹配、节点/存储满足、维护/备份窗口未命中、容量未 refuse、网络可达、数据驻留策略。
2. **评分**：空闲槽位、队列深度、缓存局部性（同环境指纹的产物/模板）、最近成功集群亲和、构建 runner 距离、成本权重、优先级预留。
3. **预留**：写 `placement` 与槽位租约；worker 确认后生效；确认超时释放。
4. **复核**：worker 在 clone 前再查一次水位、VMID、模板、维护窗口；任一变化则拒绝并让控制面重排。
5. **粘性**：同一 run 的重试优先同集群（复用模板/spare/缓存）；基础设施故障导致集群不可用时才换集群，并写清原因。

### 9.6 节点、存储与网络

- 本地存储：VM 固定在克隆目标节点；模板必须在该节点可用；节点维护时先排空。
- 共享存储：可跨节点迁移；仍以模板可用性和网络为前提。
- 网络：CI 测试 VM 放每集群独立的隔离网桥/NAT 段（示例 `vmbr-ci` + `198.51.100.0/24`），不要直接桥到办公网；每段独立 DHCP 池与出口策略（一期默认无出站），并发上限受池大小约束；clone 前探测地址可用性；CI VM 的出站按项目 allowlist 收紧。Windows CI 构建机支持 `lan`（默认，共享开发机/局域网可达，远程 SSH/RDP 可用，防火墙默认关闭或 allowlist）和 `nat`（专用 runner，独立网段；远程登录经管理口/端口映射按需开放）两种模式；一期用 `lan`，构建机不持有 PVE 凭据，与测试 VM 二层隔离。
- 备份/维护窗口：窗口内拒绝新 run；已在跑的 run 按策略允许完成或停止；窗口变更走配置版本与审计。
- 集群故障域：集群不可用时，未开始的 run 可重排到兼容集群；已开始的 run 按 attempt 失败处理，不在另一个集群“接着跑”；避免同一 run 两个 VM 同时存在。

### 9.7 集群分组、环境与放置策略

- 集群带标签：`env`（dev/test/staging/prod）、`zone`（网络区域）、`tenant`、`capabilities`（GPU、大内存、特定 CPU）、`trust`（敏感级别）。标签是放置过滤的一等输入。
- 项目声明允许的集群组/标签，而不是逐个集群；新增同标签集群自动进入候选，减少每次扩容都改项目配置。
- 放置策略：
  - `pinned`：固定集群/节点，不可用就失败或排队，不静默漂移。
  - `spread`：同一项目的子 run/矩阵尽量分散到不同故障域。
  - `affinity`：重试/同源码优先回到上次成功集群，复用模板/缓存/spare。
  - `cost`：低优先级任务优先低成本集群；interactive 优先低延迟。
- 模板按环境分级：先在低环境验证，再提升到高环境；同一逻辑版本在每个集群独立注册摘要，不假设可复制。生产集群只接受已提升的模板版本。
- 跨环境故障切换默认禁止：prod 的 run 不能因为容量不足自动落到 test；只有项目显式允许的 group 之间才可重排。
- 数据驻留：项目可要求集群标签（如“仅内网”）；对象存储/缓存也按项目前缀和策略隔离。
- 没有多余 PVE 时的验收：用 fake transport 构造 3 个模拟集群（不同模板摘要/容量/故障注入），覆盖过滤、评分、pinned、spread、集群故障重排、模板不可用、容量耗尽；真机至少 1 个集群跑 e2e。后续有 PVE 时按同一用例补真机，fake 用例保留为回归。

---

## 10. 多 CI 实例与并发控制

### 10.1 worker 形态

- 默认：**一个 `pve-ci server` 进程内嵌一个 worker**，管理配置里的全部 PVE 集群；每个集群有独立的并发上限、VMID 分配、模板、watermark 与互斥，互不串。
- 扩展 profile：把 worker 拆成独立进程/主机；每集群一个 active leader + 一个 standby。leader 通过控制面租约选出；控制面明确拒绝续约时立即停止所有 PVE 写；仅控制面不可达时允许继续当前 attempt（见 §10.4），恢复后发现租约已转移则立即停止，由新 leader 收尾，不并行执行测试。
- 远程 standby 只上报能力、预热模板元数据，不碰 PVE 写；leader 失效且证明 owner 已死才接管，接管前先做集群对账（`qm list`、VM 标记、分配表、未收敛任务），接管后只做 teardown/回收，不续跑测试。
- 同一集群不做多 active：PVE 的 VMID、thin 池、模板、任务锁都是集群级共享资源，多 active 的收益小于一致性成本。
- 演进余地：如果单 worker 吞吐成为瓶颈，可以按集群拆分远程 worker，或把 VMID/水位/模板校验收进 DB 事务；默认单进程不需要这些。
- 远程 worker 版本与控制面有兼容窗口（N-1）；不兼容时拒绝租约并告警。
- 远程 worker 启动注册：用集群 id + join token 向控制面注册，换取短周期 mTLS 证书；PVE 凭据从本机密钥卷读取，控制面不接收明文。join token 可吊销，注册与续期都记审计。默认同进程不需要注册/mTLS。

### 10.2 队列与公平

- 全局队列 + 每集群候选队列；默认 SQLite 事务 + 进程内调度领取，扩展 profile 用 Postgres `SKIP LOCKED` 支持多副本。
- 优先级：`interactive`（agent 等待）> `normal` > `nightly` > `batch`；同级按入队时间，带 aging 防饿死。
- 公平：每项目权重 + 最大并发；单项目洪峰不能占满集群；预留 interactive 槽位。
- 配额：项目并发、每日 run 数、VM 分钟、构建分钟、存储；token 另有速率限制。
- 背压：队列满/配额尽返回 429 或 CLI exit 22，带 `Retry-After`；不允许无限排队。

### 10.3 并发控制点

| 控制点 | 作用域 | 执行者 |
|---|---|---|
| `maxParallel` | 集群 | worker（clone 前复核） |
| `maxBuilds` | 构建池 | 控制面/build runner |
| `project.maxConcurrent` | 项目 | 控制面准入 |
| `token.rateLimit` | token/agent | 接入层 |
| `spareCount` | 集群 | worker |
| 单 run 一个 VM | run | worker/分配表 |
| VMID 唯一 | 集群 | 本地分配表（默认）/ Postgres + worker 租块（扩展） |
| 单集群单 leader | 集群 | 进程内互斥（默认）/ 控制面租约（扩展） |

### 10.4 租约、心跳与接管

- 默认单进程：run 由进程内 worker 直接执行，互斥用本地锁/事务；下面几条针对“拆出远程 worker”的扩展模式。
- run 租约：worker 持有，TTL 90s，30s 心跳；心跳由独立协程发送，不被长步骤阻塞；控制面在 TTL×3 后判 **unreachable**，不直接判死。
- **stale 不等于 owner 已死**：只要 owner 的 VM 还存在、销毁未被证明，控制面不得在同一 run 上启动第二个 attempt；DB 用 `(run_id) WHERE state='active'` 的部分唯一约束兜底。
- worker 在控制面不可达时可以继续当前 attempt：本地 WAL 必须可写并先落盘；停止领取新 run、停止开始新 attempt；终态后把 verdict/证据留在本地，恢复后补传。破坏性操作（destroy/ISO 删除）前本地 WAL 不可写则停住，不凭记忆执行。
- 自治不是无限：仍受 runDeadline/vmAgeDeadline 约束；到点按超时协议停止并保现场，等控制面恢复后对账。
- 接管只做收尾：新 worker 证明 owner 进程/主机已死（或管理员确认/到 runDeadline）且 VM 标记 epoch 不匹配（或 VM 已不存在）时，adopt 仅用于 teardown/证据收集，**不续跑测试步骤**；无法证明则 abandon + 保留现场 + 标 `orphaned`，宁可等到 runDeadline/retain 上限再回收，也不并发重跑同一 run。
- 旧 worker 晚到写入：事件带 epoch，控制面拒绝；PVE 侧用标记与 digest CAS 降低风险；旧 worker 在失去租约后必须在下一个 PVE 写前自检，失败即停。
- 事件同步：worker 本地 WAL 先落盘，再批量上报；控制面缺口触发 worker 重传；WAL 丢失时以 PVE 实况 + 最后事件对账。

---

## 11. 多 agent 接入

### 11.1 身份

- 人：一期用本地账号（bootstrap 管理员创建/邀请，密码哈希、失败锁定、管理员重置/禁用）；认证实现藏在 `AuthProvider` 接口后，二期接 OIDC device code 或企业微信扫码，不改用户/角色数据模型。角色在应用内维护，不依赖 IdP 组映射（二期可加映射）。
- bootstrap：安装后用 CLI `pve-ci user add` 创建首个 org admin（密码从 stdin/终端读，不进 argv），`pve-ci token create` 签发首个 PAT；服务启动时若没有管理员，只允许本机 bootstrap CLI，不开放匿名 API。
- 传输：一期 API/UI 走 TLS（内置自签证书，CLI 用 `--cacert`）；UI 登录换 HttpOnly/Secure/SameSite=Strict session，API 用 Bearer PAT。明文 HTTP 只允许 `127.0.0.1` 调试。
- agent：项目级 service token/PAT，scope 最小化（`runs:submit`、`runs:read`、`runs:cancel`），默认 90 天过期，支持轮换与吊销。
- worker：mTLS 客户端证书，集群绑定；证书短周期轮换。
- 所有写操作记 actor（人或 agent 名称）、token id、request id。

### 11.2 API 草案

```
POST   /v1/source-snapshots         上传工作树快照（tar，sha256 校验；默认存 sources/<sha>/）
POST   /v1/login                    本地账号登录，签发 HttpOnly/Secure/SameSite session
POST   /v1/logout                   注销 session
POST   /v1/runs                     提交（Idempotency-Key 必填；source 引用 snapshot sha256）
GET    /v1/runs/{id}                状态/verdict/链接
GET    /v1/runs/{id}/events         SSE 事件流
GET    /v1/runs/{id}/logs/{step}    日志（脱敏视图）
GET    /v1/runs/{id}/artifacts/{n}  产物/归档下载（签名 URL）
POST   /v1/runs/{id}/cancel         取消
POST   /v1/runs/{id}/retry          新建 attempt（受预算/权限约束）
GET    /v1/runs/{id}/wait           长轮询（timeout<=runDeadline）
GET    /v1/projects                项目列表/配额
GET    /v1/projects/{id}/members   成员与角色
POST   /v1/projects/{id}/members   邀请/改角色（project admin）
GET    /v1/projects/{id}/tokens    项目令牌（不含明文）
POST   /v1/projects/{id}/tokens    签发/吊销（project admin）
GET    /v1/audit                   审计查询/导出（按角色）
GET    /v1/projects/{id}/ci-configs 已发布配置版本/摘要
POST   /v1/projects/{id}/ci-configs 发布新配置（maintainer，可选审批）
GET    /v1/clusters                集群/容量/健康
GET    /v1/templates               模板版本
POST   /v1/schedules               调度（admin）
POST   /v1/admin/clusters          注册/更新集群（admin）
POST   /v1/admin/tokens            签发/吊销 token（admin）
POST   /v1/admin/reap              回收（admin，默认预览）
POST   /v1/admin/templates/promote 模板发布（admin，审批）
POST   /v1/approvals               发起审批（破坏性操作）
POST   /v1/approvals/{id}/approve  批准/拒绝（授权角色）
GET    /healthz  /readyz           存活/就绪
```

内部 worker/build 通道（mTLS，不对外）：

```
POST /internal/v1/workers/register     注册/续约（cluster id + join token -> mTLS）
POST /internal/v1/workers/{id}/lease   长轮询领取 run/build
POST /internal/v1/workers/{id}/events  批量事件/心跳
POST /internal/v1/workers/{id}/complete 结果/归档上传完成
```

提交 body 要点：

```json
{
  "project": "hello-win",
  "source": {"mode": "snapshot", "sha256": "<source tar sha256>"},
  "ciConfigVersion": "sha256:...",
  "flags": {"keepOnFailure": false, "force": false, "noDestroy": false, "coalesce": true},
  "placement": {"mode": "auto|pinned", "cluster": null, "template": "win11-26h2"},
  "priority": "interactive|normal|nightly|batch",
  "matrix": [{"variant": "amd64", "template": "win11-26h2"}, {"variant": "x86", "template": "win11-26h2"}],
  "callback": {"url": "https://...", "secretRef": "..."}
}
```

响应：`202` + run id + state + links；或 `200`（幂等重放）。错误码：401/403/404/409/422/429/503。

### 11.3 幂等与重试

- 客户端网络超时后用同一 `Idempotency-Key` 重试；服务端返回原 run，不重复建。
- 同键不同 body → 409；键 TTL 24h；过期后可重用。
- agent 断线不影响 run；重连用 run id 查状态/订阅事件。
- 取消是幂等请求：终态后取消返回 200 并说明 no-op；运行中取消置 cancel_requested，worker 在下一个安全点执行。

### 11.4 异步、等待与推送

- 默认异步；`/wait` 或 CLI `--wait` 阻塞到终态或 deadline。
- SSE 事件：状态迁移、步骤开始/结束、日志片段、容量等待、告警。
- Webhook：终态/失败/取消事件，HMAC 签名，指数退避重试，事件 id 去重；目标 URL 允许列表，禁止内网地址（防 SSRF）。

### 11.5 agent 安全边界

- agent 不能拿到 PVE 凭据、不能直接 ssh/qm/pvesh、不能改账本/断言。
- 服务模式（非 `--local`）的权威 ci 配置在控制面注册表：maintainer 发布版本，run 只引用已发布版本（`config_sha` 固定）；源码快照里的 ci.json 不参与执行，runner 提交的临时配置默认被忽略。这样“agent 在快照里弱化断言”不成立。临时配置只在项目策略显式允许、且提交者有对应角色时启用，仍走同一 schema 校验并记审计。
- 本地 `--local` 模式保持 v1 语义：工作树里的 ci.json 就是权威，因为使用者本人有机器权限；这不进入团队配额/审计承诺。
- 结果输出结构化：`status/failureClass/retryable/nextAction/verdict/archive`；沿用 v1 的闭集，便于 agent 决策。
- 速率与并发配额按 token 执行；异常高频提交触发限流与审计。

---

## 12. 团队协作与控制台

### 12.1 主体与层级

- 主体：人（本地账号，二期接 SSO）、服务账号/agent（PAT）、worker（mTLS）、调度器（内部身份）、管理员（break-glass）。
- 层级：组织（单实例内一个 org）→ 项目（权限/配额/缓存/审计边界）→ 可选团队/用户组（只用于批量授权，不改变项目边界）。
- 项目成员关系是权限的唯一事实来源；团队/组只是批量授予项目角色的便捷方式。
- 跨项目默认不可见；只读共享需显式加成员或生成带时效的分享链接（二期）。

### 12.2 角色与权限矩阵

一期先固定角色，二期开放自定义角色（基于同一组 action 组合），三期接外部组映射。

| 动作 | viewer | runner | maintainer | project admin | org admin | auditor |
|---|---|---|---|---|---|---|
| 看 run/日志/归档/容量 | 是 | 是 | 是 | 是 | 是 | 是 |
| 提交 run | 否 | 是 | 是 | 是 | 是 | 否 |
| 取消自己的 run | 否 | 是 | 是 | 是 | 是 | 否 |
| 取消他人 run | 否 | 否 | 是 | 是 | 是 | 否 |
| 重跑/新建 attempt | 否 | 自己的 | 是 | 是 | 是 | 否 |
| 发布 ci 配置 | 否 | 否 | 是 | 是 | 是 | 否 |
| 管理调度 | 否 | 否 | 是 | 是 | 是 | 否 |
| 管理项目成员/配额 | 否 | 否 | 否 | 是 | 是 | 否 |
| 管理项目令牌 | 否 | 否 | 自己的（查看/吊销） | 是 | 是 | 否 |
| 管理集群/模板/凭据 | 否 | 否 | 否 | 否 | 是 | 否 |
| reap / vm destroy | 否 | 否 | 否 | 需审批 | 是 | 否 |
| 看/导出审计 | 否 | 否 | 项目内 | 项目内 | 是 | 是 |

- 本表按 §12.1「跨项目默认不可见」解释：非 org admin 的「看容量」是**过滤后的容量**——`GET /v1/capacity` 只返回调用者可读项目的分配行，别的项目的 run/vmid 不出现在响应里（2026-12-23 复评裁决，与代码一致）。
- 队列聚合数按**整个集群**口径返回，不受 §12.1 约束（2027-01-01 复评裁决，与代码一致）：
  `GET /v1/capacity` 的 `queue.depth`/`headQueuedForSeconds`（带 `scope:"cluster"`）与
  `GET /v1/runs/{id}` 的 `queuePosition`/`queueDepth` 是**车道属性而不是项目对象**——一期
  `maxParallel=1`，某条 run 的等待时间确实取决于所有人的排队，按项目裁剪会给出偏小的错误预期，
  反而掩盖「被别人的长 run 堵住」这个真实故障形态（2026-12-26/27 生产即如此）。
  标识类字段仍按 §12.1 门控：`headRunId`/`headProject`/`byProject` 只给有权读该项目的调用者，
  非 org 管理员拿不到别的项目名与 run id；`run get` 的队列读数只有数字，不含任何他人标识。
  二期引入多集群与配额后，若并发 >1 或按项目分车道，这条口径必须重新评审。
- 「管理项目令牌：自己的」指 maintainer 及以上可以**查看和吊销自己名下**的项目令牌；**签发**仍按 §25.3 只给 project admin / org admin，不因本表放宽（2026-12-23 复评裁决，与代码一致）。
- 破坏性操作（`reap --execute`、`vm destroy`、`no-destroy` 延长保留、模板发布/淘汰、集群排空、凭据轮换）要求 project admin 或 org admin；生产敏感集群的双人审批接口预留，但**暂不实现，默认关闭**，当前直接按角色校验。
- 审批是一个独立对象：请求人、动作、目标、TTL、批准人；未批准前动作不执行；过期作废；全程审计。
- 权限检查在 API 层做一次，worker 只持有本次 job 的能力令牌，不信任客户端传入的角色。

### 12.3 多 agent 与服务账号

- 每个 agent 建议独立服务账号/令牌，便于归因、限额和吊销；也可以共用项目令牌，但审计只能到“某项目某令牌”，不能区分 agent。
- 令牌 scope 最小化：`runs:submit`、`runs:read`、`runs:cancel`、`runs:retry`、`configs:read`、`schedules:manage`、`admin:*`；默认只给 submit/read/cancel。
- 令牌绑定项目、可选绑定集群 allowlist；默认 90 天过期，支持轮换与立即吊销；过期前告警。
- 每个令牌有并发/速率/每日配额；多 agent 洪峰按令牌和项目双层限流。
- agent 不能创建/提升自己的权限，不能读其他项目令牌，不能改审计；服务账号的创建/吊销由 project admin 操作。
- 多 agent 同一项目并发：同源码同 flags 合并；不同源码各自排队；配额按项目汇总，避免单个 agent 占满。
- 令牌泄漏处置：吊销令牌、审计其全部 run、必要时冻结项目提交、轮换相关密钥。

### 12.4 角色生命周期与审计

- 邀请/加入：project admin 邀请，成员接受后生效；离职/转岗由管理员禁用账号并撤销项目成员关系。
- 最后一名 project admin 不能直接移除，必须先转移；org admin 可强制接管。
- 角色变更、令牌签发/吊销、审批、登录失败、越权尝试全部写审计；审计可导出，保留期独立于 run 归档。
- 会话 cookie 只携带随机 token（库里存 sha256），属性 `HttpOnly; SameSite=Strict`，`Secure` 在 HTTPS 下必带（`servingHTTPS`：TLS 直连或 `X-Forwarded-Proto: https`）；明文回环/内网调试部署（`http://127.0.0.1`）不带 `Secure`，否则浏览器不回传 cookie、登录永远「成功但未登录」（2026-12-23 复评裁决：与代码一致，生产部署一律 TLS，见 §25.7）；写请求**只有以 cookie 认证成功时**才校验 `X-CSRF-Token`（Bearer/PAT 没有 cookie 语义，不校验）；cookie 与 Bearer 同时出现按 §25.3 拒绝。
- `audit_log` 用 SQLite trigger 禁止 UPDATE/DELETE，应用层没有改删路径。
- break-glass 管理员账号单独审计、单独告警；日常不用。

### 12.5 控制台

页面：

- **总览**：队列深度、容量与水位、集群健康、spare、最近失败、告警。
- **运行**：筛选（项目/集群/状态/actor/时间）、实时状态、耗时、缓存命中。
- **运行详情**：时间线、步骤、日志尾随、verdict、attestation、归档、重试/取消。
- **项目**：成员、配额、ci 配置版本、调度、通知、保留。
- **集群/模板**：能力、节点、存储、VMID、模板版本、维护窗口。
- **调度**：下次触发、错过策略、最近触发。
- **审计**：不可变查询与导出。

控制台只通过 API 操作；不直连 PVE；默认只读，写操作按角色显示。SSE 推送；移动端可用。

---

## 13. 缓存、合并与矩阵

### 13.1 身份与环境指纹

沿用 v1 的长度前缀哈希，v3 增加：

```
source_digest = sha256(HEAD + tracked diff + 工作树快照 + 快照内文件清单)
config_sha    = sha256(ci.json 原始字节 + schema 版本)
buildEnv      = sha256(构建镜像 digest + 工具链版本 + 关键环境变量)
envFingerprint= sha256(template digest + PVE 版本 + qemu machine type +
                       CPU 型号/关键 flags + VM 配置)
preKey        = sha256(source_digest + config_sha + pve-ci 契约版本 +
                       guest 资产摘要 + template 选择(逻辑名称/版本约束))
# 一期单构建环境：buildEnv 为常量，不进 preKey（只进 fullKey/identity）；二期多构建环境时加入。
fullKey       = sha256(preKey + products_sha + envFingerprint + buildEnv)   # envFingerprint=模板/PVE/QEMU 摘要；buildEnv=构建机工具链
identity      = sha256(preKey + products_sha + envFingerprint + buildEnv + stage manifest)
```

- `preKey` 在提交时、构建前、放置前就能算：模板只放逻辑名称/版本约束，不放解析后的摘要；构建缓存按它复用，可跨集群。
- `envFingerprint` 在放置解析出具体模板摘要后才完整；`fullKey`/`identity` 因此绑定真实执行环境，结果缓存不会跨不兼容模板/CPU/QEMU 复用。
- 工作树快照必须包含所有脏 tracked 文件与 stage 集合内 untracked 文件；不包含它们会导致“同 HEAD 不同工作树”被错误合并。
- 构建镜像 digest 与工具链版本进入 `buildEnv`；换镜像/换工具链必须失效构建缓存。
- guest 脚本与执行契约由控制面按版本发布为不可变 artifact，run 身份用契约版本 + artifact 摘要；worker 领取时校验摘要，不匹配就拒绝。这样 N-1 worker 不会因为各自内置脚本不同而产生不同身份。

### 13.2 构建缓存与结果缓存

- 构建缓存：preKey（一期不含 buildEnv，见 §13.1；二期加入）→ 产物束（manifest + 文件 + 哈希）；命中后校验每个产物，缺一即 miss。
- 结果缓存：fullKey（含 envFingerprint）→ 最近一条封存 verdict；只接受 `passed + this-run + 产物存在`；单调 seq，旧绿不得覆盖新红；默认 72h，项目可调。
- 缓存作用域：默认项目级；跨集群复用仅当 `envFingerprint` 完全一致且项目显式开启；不按集群 ID 复用。
- 缓存条目只引用本地内容寻址目录（默认）或对象存储（扩展）；GC 与归档保留策略联动，不删除仍被 run 引用的产物。

### 13.3 合并（coalescing）

- 同一项目、同一 preKey、同一 flags、同一 placement 约束（自动放置时还要同一解析后的 `envFingerprint`）的并发请求，选一个 leader，其余 attach；follower 得到 leader run id、阶段和最终 verdict。
- flags 不一致（如 `no-destroy`、`force`）不合并；placement 不一致（pinned 不同集群/模板）不合并。
- leader 取消/失败：followers 不自动继承绿色；按各自策略重新排队或返回 leader 结论。
- attach 有等待上限；超时返回 leader id，agent 可自行轮询。
- 合并只减少重复 VM，不改变任何 run 的审计记录；每个 follower 仍有自己的 request 记录和 actor。
- 自动放置的合并组由控制面统一解析一次环境（集群/模板摘要），组内共享；解析后环境不一致的请求退出合并、各自排队。
- 请求可显式 `coalesce:false` 关闭合并（例如需要独立的开跑时间/隔离证据）；关闭后按普通 run 排队。

### 13.4 矩阵运行

- 父 run 带 `matrix` 变体列表（模板版本、架构、ci 覆盖、集群约束）；每个变体是一个子 run，独立 attempt/VMID/verdict。
- 父 run 聚合：全部 passed → passed；任一 test_failed → failed；任一 infra_failed → 按重试预算处理；取消向下级联。
- 子 run 结果可复用缓存；父 run 的 `no_change` 仅当所有子 run 都是缓存命中。
- 配额按子 run 计数；UI 分组展示；告警按父 run 聚合，避免变体风暴。
- 矩阵是“组合场景”的正式表达，不用脚本在外部拼多次提交。

---

## 14. 调度器

- 默认单进程内置调度，无需 leader 选举；扩展 profile 用控制面副本 + Postgres advisory lock/租约表选主，副本故障后秒级接管。
- 每个 schedule：项目、cron、时区、集群选择器、模板选择、flags、优先级、错过策略、blackout 日历。
- 触发幂等键 `schedule:<id>:<fire_time_utc>`；HA 重复触发不产生重复 run。
- 错过策略：`skip` / `once`（合并为一次）/ `catch_up`（上限 N 次）；默认 `once`，与 v1 的 launchd 语义一致；项目可改。
- 时区：存储 UTC，按 schedule 时区计算 next fire；DST 通用处理；中国无 DST 但设计不假设。
- 抖动：同一时刻的夜间任务按项目哈希错开 0–15 分钟，避免 thundering herd。
- 维护/备份窗口：窗口内不触发；已排队 run 延迟到窗口后；已在跑 run 按集群策略完成或停止。
- 外部调度兼容：cron/launchd/CI 系统仍可调用 `POST /v1/runs`；单机模式保留 `deploy/scheduler/` 脚本。

---

## 15. 可靠性与恢复

### 15.1 故障矩阵

| 故障 | 行为 | 证据/恢复 |
|---|---|---|
| 控制面副本崩溃 | LB 切到其他副本；worker 心跳重连 | 无状态，会话/租约在 DB |
| Postgres 主故障（扩展） | 短暂 503；worker 暂停新 run，继续当前 run（本地 WAL） | failover 后按事件对账 |
| SQLite 损坏/磁盘满（默认） | 拒绝新写入，当前 PVE 操作不凭记忆继续；只读页面/日志 | 从备份恢复；校验事件；丢的 run 标 lost/aborted |
| worker 崩溃 | run 租约过期 → unreachable；standby 不重派；证明 owner 死或到 runDeadline/人工确认后接管收尾 | PVE `qm list`、VM 标记、分配表、本地 WAL |
| 集群 leader 租约丢失 | 控制面明确拒绝续约 → 旧 leader 立即停止 PVE 写；新 leader 对账后收尾 | 事件 epoch；VM 标记；单 attempt 唯一约束 |
| PVE 节点故障 | 本地存储 VM 丢失/不可达；run 按 attempt 失败；共享存储可迁移 | 任务日志、VM 状态、节点健康 |
| 整个集群不可用 | 未开始 run 重排兼容集群；已开始 run 失败并保留证据；不跨集群续跑 | 集群健康、模板可用性 |
| 控制面与 worker 网络分区 | worker 继续当前 attempt（本地 WAL），不接新 run；控制面不重派旧 attempt；恢复后补事件 | 恢复后批量补传；缺口对账；owner 证明死亡才 teardown |
| 归档存储不可用/满（本地盘或对象存储） | run 可完成测试与 teardown，但归档 pending；整体不绿；缓存不写 | 重试写入；告警；恢复后补传 |
| PVE 任务卡住/锁 | 先等任务收敛；证明 stale 才允许 unlock/skiplock；超时告警 | `tasks/<upid>` 状态与日志 |
| QGA 中途死亡 | 先判真死因：guest 崩溃/无收尾 marker → test_failed；仅传输故障 → infra_failed；证据不足 → aborted | qm status、bootId、QGA 服务状态、日志 |
| 时钟偏差 | prechecks fail-closed；deadline 用单调时钟 | NTP、bootId、时间戳 |
| 账本/事件写不进去 | 在下一个破坏性 PVE 写前停止；不静默降级 | 本地 WAL、控制面事件、告警 |
| 重复调度触发 | 幂等键去重 | 调度触发记录 |
| 缓存内容损坏 | 取用时校验 sha256；失败隔离并回退真跑 | 对象存储校验、缓存条目状态 |
| 归档完整性损坏 | reader 校验 checksums；历史绿降级显示 | 归档封存清单 |

### 15.2 写前账本与恢复协议

- worker 本地 WAL：每个 PVE 写前 fsync 意图（op id、run、epoch、参数摘要）；操作结果再写一条。
- 同步：批量上报控制面事件表；控制面按 `(run, epoch, seq)` 去重；缺口要求重传。
- 恢复：任意 worker 启动/接管先对账：
  1. 读集群 VM 列表、标记、config digest、任务列表；
  2. 与分配表、run 事件、WAL 比对；
  3. 非终态且 owner 失联 → 标 `unreachable`，不自动判死；
  4. 证明 owner 已死且标记有效 → adopt（只做 teardown/证据收集）；无法证明 → abandon + 告警；
  5. 终态且超过保留 → destroy（带证明）；
  6. 无主 ISO/探针 → 按引用计数回收。
- 候选绿不继承：进程死在 candidate 与 teardown 之间，VM 已不存在则记 `aborted`；VM 仍在则先标 `unreachable`，接管者只做 teardown 和证据收集后记 `lost`，不把候选绿补成最终绿。需要重跑就是新 run/attempt。

### 15.3 reaper 分层

- worker 本地 reaper：最高频，拥有 PVE 实况；按 HMAC 标记、账本、任务收敛三级证据回收。
- 控制面 reconciler：处理跨集群的 stale run/租约/配额泄漏；只发指令，不直接 destroy。
- 外部定时兜底：默认用进程内调度；也可以关掉内置调度，用 launchd/cron 调 API；扩展 profile 由多副本控制面 HA 调度。
- 任何 destroy 前必须：本集群 CI 段内、标记 HMAC 有效、分配表/账本对得上、相关 PVE 任务收敛；否则只告警。

### 15.4 灾难恢复

- 默认：SQLite 每日/定期备份 + 归档目录；每季度恢复演练（RPO ≤24 小时，明确接受）。
- 扩展：Postgres WAL 归档 + PITR（RPO ≤5 分钟）；对象存储版本化/不可变桶；跨桶复制可选。
- 控制面恢复：先恢复 DB/归档，再启动；远程 worker 重新注册；in-flight run 标 lost/aborted，不自动重跑测试。
- worker 恢复：重新注册、对账、清理孤儿；保留现场按原 TTL。
- 审计：恢复后审计日志与事件连续性校验；缺口记录。

---

## 16. 安全

### 16.1 信任边界

```
用户/agent --(本地账号/外部 IdP/PAT)--> 控制面 --(同进程/扩展 mTLS)--> worker --(PVE API/受限 SSH)--> PVE
   |                          |                  |
   +-- 只见自己项目            +-- 不持 PVE 凭据   +-- 只执行 schema 化操作
```

### 16.2 PVE 凭据

- 一期定案（2026-12-16 评审）：**SSH 通道 + root 侧白名单 wrapper**，不建 API token、不用 root 登录。controller 以 `pve-ci` 登录；`authorized_keys` 用 `command="sudo /usr/local/sbin/pve-ci-host",restrict,from="<控制器 LXC 固定地址>"`；sudoers 用一个 drop-in，含两行：`Defaults:pve-ci env_keep += "SSH_ORIGINAL_COMMAND"` 与 `pve-ci ALL=(root) NOPASSWD: /usr/local/sbin/pve-ci-host`。**`env_keep` 那行不能省**：sudo 默认 `env_reset` 只保留 TERM/PATH/HOME/MAIL/SHELL/LOGNAME/USER/SUDO_* 与 `env_keep` 白名单，`SSH_ORIGINAL_COMMAND` 会被清掉，wrapper 拿不到动词（sudoers(5) 已核）。
- wrapper 协议：客户端**只发裸动词**（`^[a-z0-9-]+$`，不带参数、不带 sudo 前缀），sshd 把整行放进 `SSH_ORIGINAL_COMMAND`；wrapper 对整行精确匹配，多词、引号、分号、换行一律拒绝；参数走 stdin，wrapper 不做 shell 求值。**ssh 命令里 destination 之后不能再有 `--`**（它会并入 `SSH_ORIGINAL_COMMAND`）。
- 每个动词写死**参数元组**（顺序、类型、取值范围、行数），多余行一律 `exit 65`。`qm-guest-exec` 例外用「先读条数 N（≤64），再读恰好 N 行，逐行过 guest 参数白名单」的元组。命令行标志（`--skiplock`、`--forceStop`、`--purge` 等）只由 host 侧常量决定，**绝不从 stdin 取**；`qm-set` 按用途拆成 `qm-set-tags|digest|scsi-iso|protection|delete`，每种的键集合固定。`iso-put`/`mirror-put` 用「参数行 + 长度前缀二进制帧」格式，不接受裸行混排。
- wrapper 动词表（一期 transport 的每个远端调用都必须映射到表内动词，不允许保留内联远端命令）：
  - VM 生命周期：`qm-clone|qm-set-tags|qm-set-digest|qm-set-scsi-iso|qm-set-protection|qm-set-delete|qm-start|qm-stop|qm-shutdown|qm-destroy|qm-unlock|qm-config|qm-status|qm-list|qm-pending|qm-listsnapshot`。
  - QGA：`qm-agent|qm-guest-exec|qm-guest-exec-status|qm-guest-cmd`（子命令与参数各自白名单）。
  - 存储：`pvesm-list|pvesm-path|storage-status`、`lvs|vgs|thin-water`。
  - 只读 PVE 查询：`pvesh-get <path>`，path 只允许固定模板：`/nodes/<node>/status`、`/nodes/<node>/storage`、`/nodes/<node>/storage/<id>/status`、`/nodes/<node>/storage/<id>/content`、`/nodes/<node>/tasks`、`/nodes/<node>/tasks/<upid>/status|log`、`/nodes/<node>/qemu/<vmid>/config|status|status/current|pending|agent/file-read`；`<vmid>` 必须在 900–999 或部署期登记的模板 VMID（模板只读）。
  - ISO：`iso-alloc|iso-put|iso-path|iso-delete`（volid 必须解析到 `<iso-storage>:iso/ci-*.iso`；`iso-put` 有大小上限，超限清理）；`sha256`/`iso-delete` 先 `realpath`+`lstat` 校验，**realpath 后必须落在允许前缀内，无论是否 symlink，前缀外一律拒绝**。
  - 日志镜像：`mirror-put|mirror-get|mirror-probe-delete`（根是 host 侧常量，不接受调用方传根）。
  - 任务与审计：`task-status|task-log`、`ssh-audit`、`exposure-probe`（IP 必须在 host 侧配置的 CI 网段内）。
- wrapper 自己校验：`..`、绝对路径、VMID 段（**写动词**只允许 900–999；**只读动词**允许 900–999 ∪ 部署期登记的模板 VMID）、volid 前缀、镜像路径前缀；不执行任意 shell。`command=` 强制命令使 exec/subsystem 请求一律被拒，scp/sftp 不可用（`restrict` 只关转发/PTY/X11/agent），ISO 一律经 `iso-put` 流式写入。控制器不能传镜像根或校验基准。
- 一期不用 PVE API：QGA 仍走 `qm agent` 与 `pvesh-get .../agent/file-read`，ISO 经 wrapper 的 `iso-alloc/iso-put` 写入，VM 生命周期走 wrapper 的 `qm` 动词。API token + API transport 排到二期。
- **不要把 PVE ACL 当作宿主命令的兜底**：`qm`/`pvesh` 在宿主本地以 root 执行，不经过 PVE ACL；真正的边界是 wrapper 动词白名单、参数校验、VMID/模板段限制与来源地址。一期不建池/ACL（对 root 路径无效），池与 ACL 只随二期 API token 方案出现。
- 特殊集群（旧版本、无法装 wrapper）才回退 v1 的 root SSH + 命令模板 + 每集群独立 key；该回退在集群能力里显式标注，安全等级降级并在审计中记录。
- 凭据轮换：双凭据窗口；worker 热加载；旧凭据到期前告警。

一期受限 SSH 账号（一期前置，开工时执行）：

- 账号：PVE 宿主上的专用用户 `pve-ci`（无交互 shell 风险由 SSH 强制命令/白名单约束），只允许 `pve-ci` 控制器 LXC 的来源地址登录；控制器侧专用 ed25519 key，不复用任何人的私钥。
- sudo 规则：唯一一条命令规则 `pve-ci ALL=(root) NOPASSWD: /usr/local/sbin/pve-ci-host`，加上面那行 `env_keep`；`qm`/`pvesm`/`lvs`/`journalctl` 由 wrapper 内部以 root 调用，不单独授权。不授 `sudo ALL`、不授 shell、不授 `SETENV`/`-E`。
- 来源与取值：`authorized_keys` 用 `restrict,from="<控制器 LXC 固定地址>"`；来源不在名单内直接拒绝，不靠 PVE ACL 兜底（对 root 路径无效）。
- 验证：只读盘点现有 user/pool/ACL；再用一次性 VM 在 900–999 做 clone/start/stop/destroy 隔离验证；显式验证该用户不能改 100/899、不能改 datacenter。
- 存储：控制器侧 SSH key 只写 LXC 上 0600 文件；不进 git/日志/聊天/Web。记录权限清单与 key fingerprint，便于轮换。
- 回滚：撤 sudo 白名单 → 撤 ACL → 删池/用户；模板与 VM 不动。
- 执行时机：一期 LXC 就绪后、第一次真机 run 前。

### 16.3 构建与供应链

- 构建镜像按项目固定 digest；基础镜像与工具链锁定版本；SBOM 可选。
- 沙箱：非 root、只读根、无 PVE 凭据、无宿主 docker socket、CPU/内存/时间/产物大小限制；网络出口按项目 allowlist（包镜像/依赖源）。
- 构建密钥只注入沙箱环境/临时文件，任务结束销毁；日志脱敏。
- 源码快照可能含敏感文件：项目配置排除规则；上传前扫描已知密钥模式；命中则拒绝或要求确认。
- 依赖与镜像签名校验；不在 worker 宿主上执行项目脚本（除非项目显式选择同机构建并接受风险）。

### 16.4 多租户与产物

- 项目级 token、缓存、产物前缀、归档 ACL；跨项目默认拒绝。
- 产物下载用短时效签名 URL；审计下载。
- 日志脱敏在 worker 读回层做（v1 规则沿用），归档内容保持脱敏后内容；原始证据是否保留由项目策略决定。
- 审计不可变；管理员操作与 break-glass 单独记录。

### 16.5 接入面

- 一期本地账号：强口令、失败锁定、管理员重置/禁用、会话短；二期接 OIDC/企业微信，统一走 `AuthProvider`；CSRF；CORS 白名单；请求体大小上限；速率限制。
- Webhook 目标 allowlist，禁止内网/元数据地址；HMAC 签名；重试上限。
- SQL 参数化；输出转义；管理端点单独鉴权。
- 控制台默认只读；破坏性按钮二次确认 + 角色校验 + 审计。

---

## 17. 可观测性与运维

### 17.1 指标

- 队列：深度、等待时长 p50/p95、按项目/优先级。
- 运行：状态计数、阶段耗时、成功率、失败类别、缓存命中率、合并率。
- 集群：心跳年龄、槽位使用、thin data/meta、VMID 空闲、DHCP 余量、模板可用性、spare 状态。
- 构建：排队、时长、失败类别、产物大小、缓存命中。
- 存储/归档：上传失败、积压、完整性错误。
- API：QPS、延迟、4xx/5xx、限流。
- 审计/安全：认证失败、越权尝试、token 轮换。

### 17.2 日志与追踪

- 结构化日志，字段含 `run_id/attempt_id/project/cluster/worker/actor/request_id`。
- OpenTelemetry 链路：API → 控制面 → worker → PVE 调用；构建单独链路。
- 事件流与日志分离：事件是状态真相，日志是大文本证据。
- 服务日志抓重点：只记状态迁移、错误/告警、关键决策（放置、缓存命中/失效、容量拒绝、权限拒绝）和慢操作；不逐条记录步骤 stdout，步骤证据单独存 `steps/*.log`。
- 级别：默认 info；高频轮询/心跳降 debug 或采样；失败带上下文和 request id；日志中不写 token、密码、完整命令载荷、guest 敏感路径。
- 自动轮转：服务日志按大小 + 天数滚动（如单文件 50 MiB、保留 5 份、按天压缩、最长 14–30 天），或交给 systemd/journald 的 `SystemMaxUse`/`MaxRetentionSec`；run 归档按项目保留策略单独清理，不和服务日志混在一起。
- 磁盘保护：状态目录设置水位；日志/归档超过配额先告警、再按“成功归档最旧优先”清理；断言引用的 `steps/*.log` 永不截断，非断言的大日志可截断并标注。
- UI 默认只显示摘要和尾部，完整日志按需下载；下载走脱敏视图。

### 17.3 告警

- 集群不健康、worker 心跳丢失、队列超过 SLO、thin 超阈值、VMID 不足、DHCP 不足、归档积压、缓存/对象存储错误、认证异常。
- 告警去重（dedup_key）、分组、静默窗口；项目级通知渠道；infra 告警走 on-call。
- 告警恢复也要通知；避免“只报红不报绿”。

### 17.4 SLO 与容量

- 建议 SLO：API 可用性 99.9%；有容量时 interactive 排队 p95 < 10 分钟；nightly 在 07:00 前完成率 >95%；归档封存成功率 >99.5%。
- 容量规划按历史 VM 分钟、并发峰值、存储增长；每季度复核 `maxParallel` 与 spare 数。
- 用量按项目统计 VM 分钟、构建分钟、存储与缓存占用，既用于配额，也可导出做内部结算；统计口径写入审计/报表，避免“谁用了多少”靠猜。
- 压测：控制面 API、队列吞吐、worker 并发 clone、对象存储上传；不在生产集群压测。

### 17.5 升级与运维

- 控制面：滚动升级，API 版本兼容 N-1；DB 迁移 expand/contract；调度器 leader 切换。
- worker：排空（drain）→ 升级 → 取消排空；排空期间不领新 run，当前 run 完成。
- 模板：发布/验证/切换/淘汰四步；升级窗口避开夜间高峰。
- 备份/恢复演练；密钥轮换演练；集群故障演练（模拟节点下线、worker 被杀）。
- Runbook：队列堵塞、集群不可用、归档故障、DB failover、token 泄露、误删告警。

---

## 18. 部署形态

### 18.1 默认：单二进制（推荐）

- 一期落点：PVE 上的 **LXC（unprivileged）**，1–2 vCPU / 1–2 GiB / 20–40 GiB；管理口接 vmbr0（静态 `192.0.2.10` 或 DHCP），测试 VM 走独立 NAT 网桥（见 §18.5）；systemd 托管，状态目录在 LXC 卷上。
- 一个 `pve-ci server` 二进制，内嵌 API、Web 控制台、调度、worker、构建编排；状态在 SQLite + 本地目录（`/var/lib/pve-ci` 或 `~/.local/state/pve-ci`）。
- 用 systemd 托管，监听内网地址；不需要 Docker、Postgres、对象存储、Kubernetes。
- 适合从单人开发到中小团队、单集群到少量多集群；`maxParallel` 按主机资源调。
- 备份：停服复制或在线 SQLite backup + 归档目录；LXC/VM 直接打 PVE 快照。
- 限制：单机单点、SQLite 写入串行；需要 HA、多主机隔离或大规模并发时切扩展 profile（§18.3），API 和数据模型不变。

### 18.2 部署位置对比

| 位置 | 判断 | 说明 |
|---|---|---|
| **PVE 里的 LXC（推荐）** | 首选 | 轻量（1–2 vCPU / 1–2 GiB 起步）、PVE 快照/备份/迁移现成、和 PVE 同网段访问 API/SSH 方便；unprivileged 即可；不需要在容器里再跑 Docker |
| Linux VM（PVE 里或同网段） | 需要 Docker/构建隔离时选 | 可跑 Docker/Compose、多项目构建镜像、更强隔离；建议 2–4 vCPU / 4–8 GiB / 50–100 GiB |
| PVE 裸机 | 仅试点/应急 | 二进制 + systemd 能跑、开销最低；但把 CI 控制器和 hypervisor 耦在一起，资源争用、PVE 升级/重启会影响 CI，安全面也混在一起；不建议长期形态 |
| Docker 容器 | 可选 | 单二进制镜像；跑在 VM 或支持嵌套的 LXC 里；不要把 Docker 装在 PVE 宿主上 |

LXC 注意事项：

- 网络：LXC 管理口接 vmbr0 静态地址或 DHCP，控制器要能访问各 PVE 的 API（默认 8006）和受限主机 SSH；UI/API 走 TLS，只对内网开放。CI 测试 VM 不桥到办公网：放独立 NAT 内网段，由双网卡网关 CT（管理 + 测试）做 DHCP/DNS/NAT 和默认拒绝的转发规则（§18.5）。Windows CI 构建机支持 `lan`（默认，局域网可达，远程 SSH/RDP 登录，防火墙默认关闭/可选 allowlist）和 `nat`（专用 runner）两种模式；一期用共享开发机 `lan`。
- 权限：unprivileged LXC 够用；不要为了省事给特权容器；二期 PVE API token 用最小权限，每集群独立。
- 存储：状态目录放在 LXC 卷上；需要大归档时挂 NFS/大盘，或把归档放 PVE 的共享存储。
- 构建：Go/Go-winres 等工具链装在 LXC 里即可；需要 Docker 构建镜像时改用 VM。
- 备份：PVE 快照 + 定期导出 SQLite/归档；恢复后重新渲染配置/证书（如有）。

### 18.3 扩展 profile（同一 API）

需要多主机隔离、HA、跨站点或大并发时，按组件逐步拆：

| 档位 | 形态 | 适用 |
|---|---|---|
| 轻量（默认） | 1 个 `pve-ci server`（LXC/VM），SQLite + 本地归档，内嵌 worker/调度/构建 | 1–3 集群、≤10 用户、单机并发 ≤4 |
| 中等 | 控制面 + Postgres + 本地/共享卷归档；worker 可仍内嵌或按集群拆远程 | 3–10 集群、10–50 用户、需要更长历史和并发 |
| 大规模 | 2+ 控制面副本 + Postgres HA + 对象存储 + 每集群远程 worker（active/standby） | 10+ 集群、50+ 用户、HA/多站点 |

- `pve-ci server` 控制面 2+ 副本 + Postgres（主备/PITR）+ 对象存储（S3/MinIO）；调度器 leader 选举。
- 每集群一个远程 worker（active/standby），mTLS 接入；控制面不持 PVE 凭据。
- 构建 runner 独立池；按项目镜像。
- 可选 Kubernetes：控制面 Deployment，worker 每集群 Deployment（lease 选主）；PVE 操作不放进 K8s Job。
- 迁移：SQLite 导出到 Postgres；本地归档搬到对象存储；worker 从内嵌切远程；客户端/任务/审计模型不变。单机模式可继续保留给开发与应急。

### 18.4 容器镜像与构建

- `pve-ci-server`：单二进制镜像；无 PVE 凭据（默认内嵌 worker 的例外见下）；只读根 + 状态卷 + 配置/密钥卷；健康检查 `/healthz`。
- `pve-ci-worker`（扩展）：执行引擎 + PVE 客户端；挂载凭据/scratch；非 root；健康检查。
- `pve-ci-build-<project>`（可选）：项目工具链；构建时挂源码只读、产物输出卷；无网络或 allowlist。
- ISO 组装默认在控制器/构建侧完成：Linux 带 `xorriso`/`genisoimage`（UDF + Joliet），macOS 单机模式继续用 `hdiutil`；两种实现共用同一套 manifest/文件集/nonce 校验。preflight 的 build-chain 按平台区分：macOS 查 `hdiutil`，Linux 查 `xorriso`/`genisoimage`。
- 一期 hello-win 用已搭建的 Windows CI 实例构建。实例需装 Go、bash/Git Bash（`core_perl`/`shasum`、Python 等按项目自备，不进核心假设），并保证每轮独立工作目录、产物哈希回传、实例无 PVE 凭据。
- Linux 容器构建作为后续可选后端，不阻塞一期；等有跨项目需求或 Windows 实例成为瓶颈再迁。
- 若某项目确实依赖 macOS 签名/打包，则该项目显式声明 macOS build runner；构建平台是项目配置，不是全局假设。
- 镜像固定 digest；启动时校验版本兼容；健康检查区分“进程活”和“能连 PVE/控制面”。

### 18.5 网络、备份与升级

- 默认单机：控制器出站访问 PVE API/SSH；UI/API 用 TLS 监听内网（一期内置自签证书，CLI 用 `--cacert`）；不要求入站到 PVE。
- 测试网络：CI 测试 VM 放独立 NAT 段（示例 `vmbr-ci` + `198.51.100.0/24`），双网卡网关 CT（管理 + 测试）提供 DHCP/DNS，默认拒绝转发；一期 hello-win 测试 VM 默认无出站；需要出站的项目由 guest 防火墙按目的地址放行，网络层再兜底。需要访问 CP/依赖源的项目按目的地址 allowlist 放行。
- 构建机网络：支持 `lan` 和 `nat` 两种模式。`lan` 为默认：共享开发机留在管理网，局域网可远程 SSH/RDP 登录，Windows 防火墙默认关闭；需要时切 allowlist，只放行控制器/管理员。`nat`：专用 build runner 放独立网段，网关默认拒绝；远程登录可经管理口/端口映射按需开放，Windows 防火墙仍默认关闭。一期 hello-win 用 `lan` + 防火墙关闭；构建机不持有 PVE 凭据，与测试 VM 二层隔离。
- NAT 不是网桥自带的：PVE 不会因为新建网桥就提供 NAT；必须显式部署双网卡网关 CT 或宿主防火墙，并用默认拒绝验证。NAT 只隐藏入站，出站仍要靠转发规则限制到办公网。
- 备份：SQLite 热备/停服复制 + 归档目录；LXC/VM 快照；每季度恢复演练。最小 profile 接受 RPO ≤24 小时；扩展 profile 用 PITR。
- 升级：停服 → 打 LXC 快照 → 替换二进制 → **显式 `pve-ci server migrate`** → 起服；server 启动只校验 `schema_version`，不匹配就拒绝启动（不做隐式自动迁移）。归档格式向后兼容。
- 监控：默认看 `/healthz`、状态页、日志告警；扩展接 Prometheus/OpenTelemetry。
- 凭据：默认本机 0600 文件/systemd credentials；不要写进命令行参数、日志、Web 页面。密钥轮换后重启或热加载。

---

## 19. 使用场景与组合矩阵

### 19.1 典型使用场景

| 场景 | 触发 | 关键行为 | 阶段 |
|---|---|---|---|
| 单人或单 agent 快速回归 | CLI `--local` 或 API 提交，interactive | 单集群、短队列、失败保现场；本地模式不需要控制面 | 一期 |
| 团队夜间回归 | 调度 cron，nightly 优先级 | 队列平滑、报告/通知、错过策略 once | 一期/二期 |
| 多 agent 并发验证同一提交 | 多个 token 同时提交同源码 | 同 preKey/flags 合并，leader + attach；配额按项目汇总 | 一期 |
| 多 agent 不同分支/不同项目 | 多个项目/分支并发 | 独立 run/VM；公平份额；缓存/产物隔离 | 二期 |
| PR/合入门禁 | Git webhook 或 CI 系统调用 API | 提交指定 ref，结果回写 webhook；可按分支策略强制 | 三期 |
| 发布前矩阵 | 父 run + matrix（模板/架构/参数） | 子 run 独立 VM；父聚合；取消级联 | 三期 |
| 失败排障与共享现场 | run 失败，keep-on-failure / pin | 保留 VM 与归档；按角色共享日志/证据；到期回收 | 一期/二期 |
| 模板升级 | 管理员发布新模板版本 | 低环境验证 → 提升；新旧共存；run 固定摘要；旧版无引用后淘汰 | 二期 |
| 多集群容量/故障 | 集群满、维护、节点故障 | 过滤/评分/重排；pinned 不漂移；跨环境默认禁止 | 二期 |
| 维护/备份窗口 | 集群窗口配置 | 不接新 run；已排队延后；在跑按策略完成/停止 | 二期 |
| 新项目接入 | 创建项目、发布 ci 配置、授权集群 | 首次 run 走完整 preflight；模板/构建镜像校验 | 一期/二期 |
| 权限与审计 | 角色变更、审批、导出 | 最小权限；破坏性操作审批；审计不可变 | 二期 |
| 离线/内网部署 | 无外网对象存储/IdP | 本地账号；SQLite + 本地归档（默认）或内网 MinIO；构建镜像内网仓库 | 一期/二期 |
| 应急销毁/回收 | 管理员 `reap`/`vm destroy` | 预览 → 证明 → 执行；审计；不碰非 CI 段 | 一期 |
| 成本/配额压力 | batch 任务、配额紧张 | 低优先级排队；配额拒绝；不抢占在跑测试 | 三期 |
| agent 断线重连 | 网络中断/超时重试 | 幂等键返回原 run；SSE/长轮询恢复 | 一期 |
| 外部 CI 系统集成 | Jenkins/GitLab/脚本调用 API | token scope；webhook 回调；退出码映射 | 三期 |
| pve-ci 自测 | 独立项目/集群/配额 | 预留槽防自锁；模板构建走特权流程 | 三期 |
| 灾难恢复 | 控制面/DB/对象存储故障 | 恢复后 worker 重注册、对账；在跑 run 标 lost/aborted | 三期 |

### 19.2 组合矩阵

| 场景 | 行为 |
|---|---|
| 同一项目同一源码，两个 agent 同时提交 | 同 preKey + 同 flags/placement → 合并；一个 leader，另一个 attach |
| 同一项目同一源码，flags 不同 | 不合并；各自排队/执行；缓存仍可共享结果 |
| 同一项目不同分支/脏工作树 | 不同 source_digest；独立 run；缓存不串 |
| 项目固定集群，集群不可用 | 不静默换集群；排队到 deadline 或失败，提示改 placement |
| 项目自动放置，集群 A 满/维护 | 过滤后选 B；模板不可用则不选 |
| 同一逻辑模板在 A/B 两个集群 | 各自 template_version；放置选可用者；摘要进入身份 |
| 模板版本升级中 | 新旧共存；run 固定摘要；旧版本无引用后淘汰 |
| 矩阵：两个架构/两个模板 | 父 run + 子 run；独立 VM；父聚合；配额按子计 |
| interactive 与 nightly 同时到 | interactive 优先；夜间可用预留槽；不中途中止已在跑的 run |
| 集群进入维护/备份窗口 | 不接新 run；已排队延后；在跑按策略完成或停止 |
| 结果缓存命中，但产物缺失/损坏 | 缓存 miss；真跑；隔离损坏条目并告警 |
| 同 fullKey 在环境指纹相同的另一集群 | 项目允许则可复用；否则本集群真跑 |
| worker 崩溃，run 在跑 | 租约过期 → unreachable；standby 对账；证明 owner 死才 adopt（只收尾），否则 abandon + 保留现场 |
| PVE 节点故障，VM 在本地存储 | run 失败/aborted；证据保留；重试按 placement 换节点/集群 |
| 控制面与 worker 断网 | worker 继续当前 attempt，不接新 run；控制面不重派；恢复后补事件 |
| 对象存储故障 | 测试与 teardown 继续；归档 pending；整体不绿；恢复后补传 |
| 取消请求与 teardown 同时发生 | 取消置 cancel_requested；teardown 必须完成；verdict cancelled；清理证据保留 |
| 测试失败后 agent 重试 | 同 run 不自动重跑；新提交是新 run；缓存不会把失败洗绿 |
| 基础设施失败 | 按预算重试（可换集群）；attempt 记录逐轮证据 |
| 配额耗尽/队列满 | 429 或 exit 22；`Retry-After`；不无限排队 |
| token 过期/被吊销 | 401；agent 重新认证；运行中的 run 不受影响 |
| 重复调度触发 | 幂等键去重；只产生一个 run |
| 长队列 + deadline | queue_refused；不启动 VM；告警 |
| 脏工作树含敏感文件 | 上传前扫描；命中拒绝或要求确认；快照仍计入身份 |
| 多租户共享集群 | 项目公平份额 + 最大并发；产物/缓存/审计隔离 |
| 模板构建作业与普通 run | 模板构建走管理员专用流程/worker；普通 run 不能改模板 |
| pve-ci 自己测 pve-ci | 独立项目/集群/配额；预留槽防自锁 |
| 集群凭据轮换 | 双凭据窗口；worker 热加载；旧凭据到期告警 |
| 控制面升级，worker 旧版本 | N-1 兼容；不兼容则 drain；拒绝新租约并告警 |

---

## 20. 边界条件清单

### 20.1 请求与权限

- 未认证/过期 token/吊销 token：401，不建 run。
- 无项目权限/跨项目读取：403；不泄露对象是否存在。
- 同幂等键不同 body：409；同 body 重放：200 + 原 run。
- 请求体超限：413；媒体类型不对（快照不是 `application/x-tar`）：415（两者与 §25.1 同口径，别把「包太大/类型不对」说成「包是坏的」）；不是合法 JSON、未知字段或类型不符：400；解析通过但领域规则不接受（flags 非法、`vm.template` 不匹配、快照/配置找不到）：422。这些都不落 run。（2026-12-23 复评裁决：本节原先把「请求体超限」写成 422，与 §25.1 的 413 自相矛盾，按代码与 §25.1 收敛；415 为 §25.1「只接受 application/x-tar」补上出口。）
- 配额/速率超限：429 + `Retry-After`；审计。
- 取消无权限：403；取消终态：200 no-op。
- webhook 指向内网/元数据地址：拒绝；重试有上限。

### 20.2 队列与容量

- 队列满/等待超 deadline：queue_refused，不占 VM。
- 集群 thin 达 refuse：不 clone；排队或失败；spare 不预建。
- thin 达 stop：停止当前 run，保留现场；告警。
- VMID 不足：回收过期 spare；仍不足则拒绝/排队；告警。
- DHCP 池不足：拒绝新 clone；提示运维扩容。
- 维护/备份窗口：不接新 run；已排队延后。
- 项目并发/每日配额：准入拒绝；已在跑不中断。
- 优先级洪峰：公平份额 + aging；interactive 预留槽。

### 20.3 构建

- 源码快照缺失/摘要不符：构建前失败，不占 VM。
- 构建镜像/工具链缺失：preflight/build 失败；不重试测试。
- 构建命令超时：`build_timeout`（Windows CI 默认 20 分钟，冷构建实测约 7 分钟）；终止进程树；不判测试失败。
- 构建产物缺失/与构建机侧哈希不符（含空清单）：`build_failed`；不进入 VM。
- 构建缓存损坏：校验失败即 miss；真构建；隔离条目。
- 产物超过大小上限：拒绝/截断非断言证据；明确错误。
- 构建密钥泄漏模式命中日志：脱敏/截断；告警；不写对象存储原文。

### 20.4 VM 与 PVE

- 模板摘要不符/模板缺失：clone 前失败；不自动换模板。
- VMID 已被占用/重复分配：分配失败；重试新号；唯一约束兜底。
- clone 超时/PVE 锁：等任务收敛；超时按 infra；不 skiplock。
- protection 未解除：拒绝 destroy；先解除再销毁；记录。
- 启动失败/QGA 不就绪：早期分诊；按 infra 或 aborted；保留证据。
- 三段哈希不符：infra/test 失败；不判绿；证据归档。
- guest 时钟偏差 >120s：fail-closed。
- QGA 中途死亡：按证据分类；不盲目重试。
- 步骤超时：taskkill /T 并证明终止；无法证明则 poisoned，停止后继步骤。
- 销毁失败/卷残留：cleanupOutcome=residue；不释放 VMID；不判绿；告警。
- ISO 删除三验证失败：不释放引用；重试；告警。
- PVE 任务卡住：等收敛；stale 证明后才 unlock；记录。
- 集群故障/节点下线：未开始重排；已开始失败；不跨集群续跑。
- 非 CI 段 VM/标记无效：永不 destroy；只告警。

### 20.5 判定与证据

- 日志 0 字节/读不到/mtime 不在窗口：infra_failed；不判绿。
- 日志首行 nonce/指纹不匹配：旧日志/串味；不判绿。
- 断言引用文件被截断：infra_failed{evidence_overflow}；不产出残缺绿。
- 候选绿后进程死亡：aborted；候选绿作废。
- teardown 未完成：不判绿；cleanup 失败不触发测试重跑。
- 归档未封存/校验失败：整体不绿；缓存不写。
- 归档 checksums 损坏：历史绿降级显示；告警。
- 缓存旧绿晚到：单调 seq 拒绝；以新红为准。

### 20.6 控制面/worker/存储

- 控制面副本故障：LB 切换；无状态。
- Postgres failover（扩展）：短暂 503；worker 暂停新 run；恢复后对账。
- SQLite 损坏/磁盘满（默认）：停止新写入与破坏性操作；从备份恢复；确认事件缺口。
- worker 心跳丢失：租约过期 → unreachable；standby 先对账，证明 owner 死或到 runDeadline/人工确认后才接管收尾，不续跑测试。
- 双 leader：租约 + epoch；旧 leader 自 fencing；PVE 标记/digest 降风险。
- 控制面与 worker 分区：worker 本地 WAL；超租约停止新写；恢复补传。
- 事件缺口/重复：按 `(run,epoch,seq)` 去重/补传；缺口告警。
- 本地 WAL 损坏：以 PVE 实况 + 最后事件对账；不确定则 abandon。
- 归档存储不可用/满（本地盘或对象存储）：归档 pending；整体不绿；拒绝新 run 或降级只读。
- 数据库迁移失败：expand/contract；回滚；不丢事件。
- 版本偏移：N-1 兼容；不兼容拒绝租约；drain。

### 20.7 调度与时间

- 重复触发：幂等键。
- 错过触发：skip/once/catch_up；默认 once。
- 时区/DST：UTC 存储，按 schedule 时区计算。
- 系统时钟跳变：单调 deadline；UTC 记录；prechecks 校验。
- 维护/备份窗口变更：配置版本 + 审计；不中断已在跑 run（除非 stop）。
- 手动触发与调度冲突：同幂等键合并；不同键各自排队。

### 20.8 安全与多租户

- PVE 凭据泄漏：worker 隔离、轮换、审计；控制面无凭据。
- token 泄漏：吊销、短 TTL、审计、限流。
- 构建沙箱逃逸：非 root/只读/无凭据/网络限制；镜像签名。
- 产物越权下载：签名 URL + 项目 ACL + 审计。
- 日志含敏感信息：脱敏；原始证据按策略。
- 审计日志被篡改：不可变存储/哈希链；导出校验。
- 供应链投毒：固定 digest、SBOM、依赖审计。

---

## 21. 从 v1 迁移

### 21.1 阶段

| 阶段 | 内容 | 验收 |
|---|---|---|
| 一期 P1 控制面骨架 | `pve-ci server` 单进程：API（含日志/归档/等待路由）、项目/令牌、本地账号（bootstrap 管理员 + 邀请）、bootstrap CLI、TLS 与 UI session、客户端源码快照上传与安全解包、ci 配置注册表（发布/摘要）、SQLite schema、事件表、审计表、run 状态机；组织级固定角色 viewer/runner/admin，项目成员表承载 project 级角色；CLI `--server`；内嵌 UI 只读 | 两个 agent 并发提交（同源码合并，不同源码排队）；同幂等键去重；快照内弱化断言被忽略；bootstrap 管理员/PAT/TLS 登录可用；状态可查 |
| 一期 P2 单集群 worker | 内嵌 worker：注册/心跳/本地锁；VMID 分配（分配表为准、失败归还）；模板注册；Windows CI 构建后端接入（实例未就绪则暂缓）；xorriso ISO 组装与校验；进程内 reconcile + reaper；单集群并发 1；本地保留与回收；同源码合并/attach | 并发 1 真机通过（并发 2 作为二期容量验收）；worker kill 不重派、到期回收；ISO 在 Linux 产出可被 guest 读取；归档可下载；LXC 部署通过 |
| 二期 P3 多集群与团队 | pipeline 拆成 Engine + Transport/Journal/Cache/Artifact 接口（一期只搬移不改语义）；单进程内多集群分组/放置/容量/维护窗口/多集群模板；多用户、完整固定角色与权限矩阵、配额、审计；多 agent 独立服务账号；调度器内置/HA；UI 操作；跨集群缓存（同环境指纹）；按需启用 Postgres/S3/远程 worker 扩展 profile | 3 个模拟集群 + 至少 1 个真机集群；配额/权限/角色负向测试；调度 HA；跨集群放置与故障重排 |
| 三期 P4 外部身份与高级能力 | OIDC/企业微信等外部身份 provider、自定义角色/组映射；矩阵 run；PR/CI 系统集成；跨集群真机扩容；HA/DR、升级/排空/备份恢复演练；容器镜像/Helm；开源整理 | 外部 IdP 登录；自定义角色；矩阵聚合；N-1 升级；恢复演练通过；新增 PVE 后多集群真机验收 |

一期只接 hello-win 一个项目做全链路验证，只开放固定角色与单集群操作，但数据库/API/身份模型按多用户、多项目、多集群设计，不埋“以后再拆”的窄字段；通用性靠“核心不绑定项目”的护栏测试，不靠第二个项目。二期开多集群/多用户/完整角色，三期接外部身份与高级能力。当前没有多余 PVE，二期验收用 fake transport 模拟 3 个集群，真机部分等新 PVE 到位后补。hello-win 构建走 Windows CI 实例；实例未就绪则其全链路验收暂缓。

### 21.2 兼容

- CLI 本地模式 `--local` 保留 v1 语义与退出码；`pve-ci run` 默认仍可本地跑。
- verdict schema 向后兼容：新增字段可选；旧 reader 忽略未知字段。
- ci.json v2 继续有效；v3 只加可选字段（placement/matrix/priority）。
- skill 输出协议不变；新增 API 字段不破坏旧 agent。
- 历史与缓存：默认不导入，v3 空历史启动；v1 归档留在 Mac，由 v1 CLI 只读。需要连续浏览时另做一次性导入工具（ledger → events、归档 → 对象存储、缓存条目校验产物后导入），作为可选工作流单独验收，不计入首版。

### 21.3 回滚

- 控制面/worker 用 feature flag 分阶段启用；出问题可回到本地 CLI + launchd。
- DB 迁移 expand/contract；不删旧列；回滚脚本保留。
- 对象存储只增不删；归档保留原目录副本直到验证。
- worker 版本可回退；控制面 API 兼容 N-1。

---

## 22. 裁决与开放项

以下是本设计主动做的裁决、用户已确认的取舍，以及仍需拍板的点。

### 22.1 已做裁决

1. **B + 单机退化模式**：控制面 + 集群 worker；单机模式同 API。理由：安全边界与多集群；代价是多一层部署。
2. **Postgres + 对象存储，不引入消息队列**：队列用 DB `SKIP LOCKED`，事件用表；规模再大再加 broker。代价：DB 压力，需分区/归档。
3. **一期 PVE 访问用受限主机通道**：`pve-ci` 用户 + 专用 key + root 侧白名单 wrapper（§16.2），不用 root 登录、不建闲置 token；二期接 PVE API token + API transport。
4. **每集群 active/standby worker，不做多 active**：一致性与 VMID/水位简单；代价是单 worker 吞吐上限，靠集群拆分解决。
5. **缓存按项目 + 环境指纹**：跨集群仅同指纹且项目显式允许；代价是部分可复用结果不共享。
6. **绿色要求归档封存**：归档失败整体不绿，但不重跑测试；代价是存储故障会阻塞“绿”的发布。
7. **默认 missed-run=once**：与 launchd 语义一致；项目可改。
8. **不做运行中抢占**：优先级只影响排队与 spare；代价是 interactive 可能等夜间 run 结束。
9. **矩阵是父/子 run**：独立 VM、独立 verdict；代价是配额与时间增加。
10. **控制台属于控制面，默认只读**：写操作按角色；不直连 PVE。
11. **K8s 可选**：不把 K8s 作为前提；容器化优先 Docker/Compose/LXC。
12. **构建失败单独分类**：`build_failed` 不重试；工具链/网络类 `build_infra_failed` 可按预算重试。
13. **worker 自治边界**：控制面不可达时，worker 可继续当前 attempt（本地 WAL），但不接新 run、不开始新 attempt；控制面在 owner 未证明死亡前不重派；接管只做 teardown/回收，不续跑测试。
14. **服务模式 ci 配置以注册表为准**：源码快照里的 ci.json 不参与执行；本地 `--local` 仍以工作树为准。这样 agent 无法通过提交弱化断言。
15. **staged 包含 ISO 组装**：ISO 在构建/暂存阶段组装并本地校验，放置后才上传到集群；Linux 用 xorriso/genisoimage，macOS 用 hdiutil；一期 hello-win 的构建走已搭建的 Windows CI 实例，不迁移到 Linux。
16. **身份一期本地、二期外部**：一期本地账号 + `AuthProvider` 接口；二期接 OIDC/企微，不改用户/角色模型。
17. **v3 不做模板自动创建、非 Windows guest、MCP server、v1 历史强制导入**：这四项列为非目标，避免把独立工程塞进首版。
18. **多集群/多用户/多 agent/多权限/角色管理：设计完整、实施分期**。一期只开单集群、固定角色（viewer/runner/admin）和基础配额；二期开多集群、完整固定角色与权限矩阵、多用户/多 agent 服务账号；三期开外部身份、自定义角色、矩阵与高级集成。数据模型/API 一期就按多租户写，不做窄化。
19. **当前无多余 PVE**：多集群行为先用 fake transport/集群模拟器验收；新增 PVE 后补真机矩阵，不因为暂时没有硬件而砍掉多集群设计。
20. **默认轻量单二进制**：SQLite + 本地目录 + 内嵌 worker/调度/UI；一期部署在 PVE LXC，需要 Docker/构建隔离时再换 Linux VM；裸机仅试点/应急，不作为长期形态；Docker 容器可选，不装在 PVE 宿主上。Postgres/S3/远程 worker/HA 是同一 API 下的扩展 profile。
21. **审批、通知暂不做**：接口/数据模型预留（`approval`、通知适配），默认关闭；需要时二期/三期再开，不影响一期权限模型。

### 22.2 已确认的一期落地参数

1. LXC：PVE `192.0.2.251`，VMID 待 Task 0 选；2 vCPU / 2 GiB / 30 GiB，管理地址 `192.0.2.10`，接 `vmbr0`；到测试内网 `198.51.100.0/24` 加静态路由，下一跳网关 CT `192.0.2.11`。
2. Windows CI：构建机支持 `lan`/`nat` 两种模式；一期 hello-win 用现有共享开发机 `<build-host>`（`<build-host>:8165`，6 vCPU/10 GiB）的 `lan` 模式，局域网允许远程 SSH/RDP 登录，防火墙默认关闭（可选 allowlist）；用专用 SSH key、`C:\ci\runs\<runId>` 独立目录、无 PVE 凭据、串行构建，超时 20 分钟。`nat` 模式留给专用 runner，远程登录可经管理口/端口映射按需开放；共享开发机的 LAN 可达性作为已知边界记录。
3. 测试网络：`vmbr-ci` + `198.51.100.0/24`，双网卡网关 CT（`192.0.2.11` / `198.51.100.1`）提供 DHCP/DNS，默认无出站；CI 测试 VM 不桥到办公网。
4. 归档保留：本地目录 30 天；磁盘到 thin 水位时先清最旧成功归档，不删仍被 run 引用的产物；服务日志 14 天。
5. PVE API token：**一期不建**（一期走 §16.2 的受限主机通道，宿主 root 路径不受 PVE ACL 约束）。二期接 API transport 时再按权限清单建用户/池/角色/token，secret 放 0600 文件。
6. 认证/TLS：一期内置 TLS（自签证书 + `--cacert`）；`pve-ci user add` 建首个 admin，`pve-ci token create` 发 PAT；UI 用 session。
7. 并发：一期 `maxParallel=1`；两个 agent 同源码合并/attach，不同源码排队；二期再验收 2。
8. 源码：hello-win 无远端，客户端 CLI 打包工作树 tar（含 `.git`/`testdata`，排除 `bin`/大二进制）上传 `POST /v1/source-snapshots`；服务端按 sha256 存 `sources/<sha>/`。
9. 审批/通知：仍按“暂不做”处理，接口预留。

其余之前挂起的点已按“实际使用场景”默认决定：PVE API token 默认可用；身份一期本地；跨集群缓存仅同环境指纹且项目显式开启；矩阵/PR 集成放三期；v1 历史默认不导入；多集群测试先用模拟器；一期只接 hello-win 一个项目。

---

## 23. 验收标准

### 23.1 功能

验收按阶段执行，前一期不为后一期“先跑起来”而降低门槛：

| 阶段 | 必过门槛 |
|---|---|
| 一期（单集群、单项目） | 单二进制 LXC 部署；SQLite + 本地归档；本地账号 + TLS + bootstrap 管理员/PAT（含过期与吊销）；组织级 viewer/runner/admin + 项目成员；只接 hello-win；源码快照解包安全（`..`/绝对路径/symlink/体积上限负向全绿）；两个 agent 并发提交（同源码合并，不同源码排队）；单集群并发 1；幂等/取消/保现场；构建失败分类（`build_failed` 不可重试 vs `build_infra_failed` 可重试）；worker kill 不重派、到期回收；进程内 reconcile + reaper；审计写入可查；归档可下载（脱敏）；升级/回滚 runbook 与备份 timer；日志重点化 + 自动轮转 |
| 二期（多集群/团队） | 3 个模拟集群放置/重排；多用户/多项目/完整角色与配额/审计；调度 HA；跨集群缓存（同环境指纹）；UI 操作 |
| 三期（外部身份/高级） | OIDC/企微登录；自定义角色/组映射；矩阵聚合；PR/CI 集成；HA/DR 与升级演练；新增 PVE 后真机多集群 |

以下是功能细则（未标阶段的按对应阶段执行）：

- 两个 agent 并发提交同一源码：合并为一个 leader，另一个 attach，两者都拿到同一 verdict。
- 两个 agent 并发提交不同源码：一期排队、互不污染；二期开单集群并发 2 后并行执行；事件/日志/产物按 run 隔离。
- 幂等：同键重试返回同一 run；同键不同 body 409。
- 多集群：有 ≥2 个真实集群时做真机放置；不足时用 fake transport 覆盖过滤/评分/故障逻辑，至少 1 个真实集群做 e2e；pinned 集群不可用时不静默换。验收报告必须写明哪些项是真机、哪些是 fake。
- 并发：一期单集群 `maxParallel=1` 真机通过；二期在容量/构建机允许时验收 `maxParallel=2`；thin/VMID/DHCP 门禁在 clone 前生效。
- worker 故障：kill active worker 后，standby 标 unreachable、不重派、不产生第二个 VM；证明 owner 死（或到 runDeadline/人工确认）后只做 teardown 回收，run 记 lost/aborted。
- 控制面故障：kill 一个副本，API 不中断；kill 全部，worker 完成当前 run 并在恢复后补事件。
- 取消：运行中取消在安全点生效；teardown 完成；verdict cancelled；无残留 VM。
- 调度：HA 下重复触发只产生一个 run；错过策略按配置执行。
- 矩阵：两个变体并行/串行按配额；父聚合正确；取消级联。
- UI（二期）：只读页面完整；角色权限负向测试；SSE 日志可用。
- 审计：提交/取消/回收/模板发布/权限变更可查、可导出。

### 23.2 可信（负向测试，必须红）

- 日志含 success 但退出码非 0 → 不绿。
- 退出码 0 但日志缺 nonce/指纹 → 不绿。
- 空日志/旧日志/哈希篡改 → 不绿。
- protection 未解除的 destroy → 拒绝。
- 候选绿后进程被杀 → aborted，不继承绿。
- teardown 失败/卷残留 → 不绿，不重跑测试。
- 归档未封存/校验失败 → 不绿，缓存不写。
- 缓存旧绿晚到 → 不覆盖新红。
- 无效标记/非 CI 段 VM → reaper 不动，只告警。
- 配额/权限/幂等冲突 → 正确拒绝，不产生 run。
- agent 在源码快照里放弱化版 ci.json → 被忽略，执行已发布配置；临时配置未授权 → 拒绝。
- 同一 run 在 owner 未证明死亡时被重派 → 唯一约束/状态机拒绝，不产生第二个 VM。

### 23.3 运维

- 默认单机一键启动（LXC/VM）；扩展 profile 可用 Compose/Helm 起控制面 + 远程 worker。
- 完整 profile 做 Postgres PITR 恢复演练；最低 profile 做每日备份恢复；对象存储归档恢复；worker 重注册对账。
- 控制面/worker N-1 升级；worker drain 不影响在跑 run。
- 容量告警、队列 SLO、归档积压告警可触发并可恢复。
- 服务日志按大小/天数自动轮转、压缩、保留上限；归档按项目策略清理；磁盘水位告警可触发。
- 密钥轮换演练；token 吊销生效。

### 23.4 性能

- API 提交 p95 < 300ms（不含排队）；状态查询 p95 < 100ms。
- 控制面 2 副本支撑 50 req/s 提交与 20 并发 SSE（压测口径）。
- worker 并发 clone 不超过集群 slots；事件上报延迟 < 5s（正常网络）。
- 归档上传吞吐满足单 run 500MiB 在 5 分钟内完成（内网对象存储）。

---

## 附录 A：状态与事件命名

- run 状态：`submitted/validating/queued/building/staged/placed/vm_leased/booting/running/collecting/verdict_candidate/tearing_down/archiving/unreachable/done`（`unreachable` = 租约过期且 owner 失联，未判死）。
- 终态：`runs.state='done'`，具体结果放在 verdict（`passed/failed/no_change/cancelled/aborted/lost`）。`state` 不再承担终态语义；worker/server/UI 一律以 `state='done'` + `verdict` 展示。
- 事件：`request_received/validation_failed/queued/build_started/build_finished/stage_built/placement_selected/vmid_allocated/clone_started/clone_done/protection_cleared/cd_attached/vm_started/ready_probe/evidence/staged/prechecks/step_started/step_finished/collect_done/verdict_candidate/teardown_started/stop_issued/start_issued/vm_stopped/destroy_issued/spare_provision_issued/spare_consume_issued/spare_discard_issued/destroyed/iso_delete_issued/iso_deleted/verdict_final/archive_sealed/lease_lost/adopt/abandon/unknown_op/reap_event`。
- 失败分类闭集：`test_failed/test_timeout/infra_failed/infra_timeout/build_failed/build_infra_failed/cancelled/aborted/queue_refused/config_invalid/internal`。
- 退出码映射沿用 v1 D7；新增 `build_failed` 映射到 10（不重试）、`build_infra_failed` 映射到 20（可重试）、`queue_refused` 映射到 22。

## 附录 B：关键表约束

- `vm_allocation`：`UNIQUE(cluster_id, vmid) WHERE state <> 'released'`。
- `lease`：`UNIQUE(kind, resource_id) WHERE active`；epoch 单调。
- `event`：`UNIQUE(run_id, epoch, seq)`；按 `created_at` 月分区。
- `idempotency_key`：`UNIQUE(actor, project_id, key)`；存 request_hash。
- `cache_entry`：`UNIQUE(project_id, full_key, seq)`；查询取 seq 最大；`env_fingerprint` 只作索引/诊断，不重复参与唯一性。**一期仍用 v1 文件缓存，`cache_entry` 表排二期。**
- `schedule_fire`：`UNIQUE(schedule_id, fire_time_utc)`。
- `audit_log`：只插入；禁止更新/删除（权限层面）。

## 附录 C：控制面 API 版本与兼容

- `/v1` 稳定；新增字段向后兼容；删除/改语义走 `/v2`。
- worker 与控制面握手带 `api_version/worker_version/capabilities`；不兼容拒绝租约。
- CLI/skill 通过 `/v1`；本地模式不经过网络。

---

## 24. 通用化与开源发布

核心是**项目无关的 CI 引擎**，不是 hello-win 专用工具；本地部署值只存在于配置和示例，不能进核心代码。

- 核心/适配器分层：`pipeline`、`store`、`worker`、`scheduler`、`server` 不出现具体项目名、集群名、主机名、IP、用户名、盘符或公司名；项目/集群/构建机/模板全部由配置和接口注入。hello-win 只作为 `examples/hello-win/` 示例。
- 配置优先：不设内置默认主机、IP、路径、token、密码或账号；缺配置就报错，不静默回退。示例用 `<pve-host>`、`<state-dir>`、`<<build-host>>` 等占位；本地覆盖文件（如 `ci.local.json`、`config.local.json`）加入 `.gitignore`。
- 接口稳定：`BuildBackend`（local/windows-ci/linux-container 后续）、`AuthProvider`（local/OIDC 后续）、`StateStore`（SQLite/Postgres 后续）、`Transport`（PVE API/fake）都按接口实现；核心不直接调具体实现。
- 测试可离线：`go test ./...` 不依赖真实 PVE、Windows 主机、网络或本机路径；多集群/构建机用 fake transport/fixture。真实链路验收单独标记，不混进单元测试。
- 跨平台：控制器支持 Linux（LXC/VM）和 macOS（本地开发）；Windows 只作为 build runner/guest，不要求控制器跑 Windows。shell/路径/编码差异走平台分支，不把 macOS `hdiutil` 或 Linux `xorriso` 写死成唯一路径。
- 仓库卫生：公开前补 README、LICENSE、SECURITY、CONTRIBUTING、GitHub Actions（`go vet`/`go test`/`gofmt`）；模块路径改为公开仓库（一期目标 `github.com/MisonL/pve-ci`）；提交历史和示例里的内网 IP、主机名、公司/项目数据、凭据必须脱敏。
- 发布门槛：`go test ./...`、`go vet ./...`、`git grep` 内网地址/绝对本地路径/项目名、secret scan、示例可启动、Linux 与 macOS 各跑一遍；未过门槛不转 public。

本文是架构草案，不包含代码改动。一期实施计划见 `docs/superpowers/plans/2026-12-16-pve-ci-v3-phase1.md`；评审通过后按该计划执行，后续阶段再拆计划。

---

## 25. 一期实现契约（2026-12-16 评审补充）

评审发现一期计划在几处新信任边界上只有"动作"没有"契约"。以下条款为一期实现的硬约束，计划里每个条款都要有对应的失败测试。

### 25.1 源码快照：上传与解包

- 上传：`POST /v1/source-snapshots` 只接受 `application/x-tar`，流式计算 `tar_sha`，超过 `MaxSourceBytes`（默认 256 MiB）返回 413；**上传时即用同一套校验规则检查结构**（路径、条目类型、体积、条目数），不通过返回 400 `path_escape`/`unsupported_entry`/`archive_too_large`，不落 `sources/`、不建 run。同一时机做**固定模式密钥扫描**（PEM 私钥块、`PVEAPIToken=`、`Bearer `、`AKIA` 前缀），命中返回 400 `secret_detected` 并审计；一期不做通用熵检测与逐项目豁免。
- 两个摘要：`tar_sha` = tar 字节流的 sha256（寻址与去重）；`content_sha` = 解包后文件清单规范化序列化的 sha256（身份与缓存键）。二者不可混用。
- 解包（`internal/source/Unpack`）：**运行时重新执行与上传期完全相同的结构校验**（不信任上传期结论），任何一条不满足即整体失败且不落盘到工作树——
  - 只接受普通文件与目录，放行 PAX/GNU 长名扩展头；拒绝 symlink、hardlink、char/block/FIFO、setuid 位。
  - 因解包发生在 Windows 构建机：`/` 与 `\` 都按分隔符处理，先归一化再逐段校验；拒绝盘符冒号、控制字符、`<>:"|?*`、分量长度 >255、分量末尾的点和空格（Windows 会吃掉，`.. ` 会别名成 `..`）、清洗后为空的分量、`.`/`..` 段。
  - Windows 保留名按**去扩展名后的基名**逐分量判断（`CON`、`CON.txt`、`dir/NUL/x` 都拒绝），再做清洗后的大小写碰撞检查；PAX/GNU 长名扩展头解析出的名字必须再过同一套规则。
  - 同一个 tar 内拒绝重复路径（后者静默覆盖前者会造成"同 sha 不同结果"）与文件/目录前缀冲突（既有 `a` 又有 `a/b`）。
  - 拒绝绝对路径与含 `..` 段的路径；清洗后必须以目标根为前缀（`filepath.Rel` 不以 `..` 开头）。
  - 单条目 ≤ 64 MiB、解包总量 ≤ 512 MiB、条目数 ≤ 20000；超限返回 `ErrArchiveTooLarge`。
  - 归属按 `(project, tar_sha)` 唯一；同一 tar 被两个项目上传时各自独立一行。
  - 运行时 `Unpack` 只校验 `tar_sha`（字节摘要），返回文件清单 `Manifest`；caller 用清单算 `content_sha` 放进身份与缓存键。
- 归属：`source_snapshots` 记 `project_id/actor/size/tar_sha/content_sha/created_at`；提交时校验快照属于该项目（或提交者对该项目有 runner 权限），跨项目引用直接 403。
- 快照里的 `ci.json` **永不执行**：执行配置只来自 `ci_configs` 注册表（`config_sha`），runner 经 `store.GetCIConfig(project, config_sha)` 直接读注册表字节；不做文件物化；快照内同名文件被忽略并有单测钉死。

### 25.2 标识符 schema

进入路径、SSH 参数、HMAC purpose、日志/归档文件名之前必须校验：

- `source_sha` / `config_sha` / `products_sha`：`^[0-9a-f]{64}$`。
- project slug：`^[a-z0-9][a-z0-9-]{0,63}$`。
- runID：沿用 v1 形状 `^[0-9]{8}T[0-9]{6}-[a-z0-9]{1,64}-[a-z0-9]{4,8}$`（§7.3）。中段是去掉连字符的 project slug（上限同 §25.2 的 64）；尾段 CLI mint 4 字符、服务端 mint 8 个 hex，两种都要收（`schema.runIDRE` 是唯一出处，宿主路径/ISO 名校验复用同一份）。
- cluster id / template id：`^[a-z0-9][a-z0-9-]{0,31}$`。
- 任何拼路径的位置先校验再用；校验失败 400，不进入存储层。

### 25.3 会话与令牌

- 会话：`sessions(id, user_id, token_hash, created_at, last_seen, expires_at, ua, ip)`；绝对 TTL 12 小时，空闲 2 小时过期；每次请求校验并滑动 `last_seen`。
- 撤销：改密、禁用账号、角色变更时删除该用户全部会话；logout 删除当条。三条都要有测试（过期 401、禁用后 401、改密后 401）。
- 令牌（PAT）：`tokens(id, project_id, subject, role, secret_hash, created_at, expires_at, revoked_at, last_used)`；默认 90 天过期；`token create` 只打印一次明文；`token revoke/list` 必须有；认证中间件校验过期与吊销。
- 角色：组织级 `viewer|runner|admin`；项目级 `viewer|runner|maintainer|admin` 存在 `project_members`。一期只发放这三个组织级角色，但表结构按多角色写；`Allowed(action)` 与项目成员检查都要做（跨项目读取 403）。
- PAT 授权不冻结：token 行只记 scope 与项目绑定，**每次请求按 `users.status` 与 `project_members` 重算当前角色**；账号禁用→401（并吊销该用户全部 token），角色降级/成员移除→403（只重算角色，不吊销 token，便于排障时保留凭据）。
- 签发上限：组织角色只能 org admin 签发；项目角色只能 project admin 签发且不得高于自己当前角色。越级签发 403 并写审计。
- 会话表含 `csrf_hash`；同一请求同时带 cookie 与 Bearer → 400，Bearer 请求不读 cookie 身份；logout 删除当条会话，旧 token 立即 401。

### 25.4 审计

- `audit_log(id, at, actor, action, target, result, detail_json)` 只插入不修改；登录失败、401/403、令牌签发/吊销、成员变更、配置发布、集群注册、run 取消、reap/destroy 全部写一行。
- `GET /v1/audit` 只对 admin/auditor 开放；审计表不随 run 归档清理；读出时 actor/target/detail 再过一遍脱敏（`archive.Redact`），兜住写入侧脱敏上线前留下的旧行。
- 登录失败/限流的审计按 IP 每分钟至多一行（`auth.auditLoginLocked`）：每次尝试都写会被撞库流量把永久审计表打爆；行内 `actor` 是尝试的用户名，`target` 是来源 IP（2026-12-23 复评裁决：此处与「登录失败全部写一行」刻意偏离，防审计表放大）。

### 25.5 构建失败分类

- verdict 闭集在一期补齐：`build_failed`（编译/守卫失败，不重试，退出码 10）、`build_infra_failed`（构建机离线/超时/传输失败，可重试，退出码 20）、`queue_refused`、`config_invalid`、`internal`。
- 退出码映射由 `cliexit.CodeForClass(class string) int` 表驱动并有测试；`build_failed` 与 `build_infra_failed` 不得互相冒充；`internal` 用 50，避免与既有 `PreflightNotReady=40` 冲突，`skill/references/errors.md` 同步。
- 重试预算：只有 `build_infra_failed` 可重试（最多 2 次，退避 30s/2m，仅限 SSH/传输/超时类错误）；`build_failed`/`test_failed` 永不重试。预算耗尽即终态。
- `buildEnv` 由构建后端采集（`Backend.EnvFingerprint`），不再由控制器探测本地工具链；Windows 后端至少纳入远端 `go version` 与 Git Bash 版本。

### 25.6 状态、账本与单写者

- 一期只有一个状态目录：`--state-dir` 同时喂给 SQLite、`pipeline.Deps.StateDir`、cache、归档、HMAC key（`<stateDir>/reap-hmac.key`，0600，创建用 `O_CREAT|O_EXCL` 并校验已有文件权限/属主）；systemd 里用 `Environment=PVE_CI_STATE_DIR=...` 固定。
- `pve-ci server` 启动即持有单写者锁（`internal/lock`）；CLI 的 `status/reap/logs` 只读，`reap --execute` 由 admin 角色或 scheduler 调用。
- 事件只有一个事实源：引入 `journal.View` 接口（`Append/Events/CurrentEpoch/RetainUntil`），v3 server 用 store 事件实现、v1 CLI 用 ledger 适配器；pipeline 的读与写都走同一个 View，不再出现"账本写一份、事件表写另一份"。
- Journal 写入失败时**不得执行破坏性操作**（clone/destroy/ISO 删除/spare 复用/回收）：意图事件写成功才执行，出错即终止该阶段并判 `internal`。覆盖 `run.go` 的 clone/stop/start、`spare` 的 Provision/Consume/Discard、`supervisor` 的 destroy、`reconcile` 的 adopt、`reap` 的 destroy，每个动词都要有「Append 失败 → 远端调用 0 次」的故障注入测试。
- `teardown` 顺序固定 shutdown → destroy → 销毁证明 → ISO 删除；两段各自记录，任一失败都不跳过另一段；ISO 删除前先写 `iso_delete_issued`。
- 任何 destroy 之前（run teardown、supervisor、reconcile、reap）都要复核所有权标记的 HMAC，且标记绑定 vmid（`run=<id>:<vmid>:<ts>`）；坏标记只告警，不销毁。
- 进程内 reconcile：启动时与每 60 秒一次，收敛四类："DB 有 run、PVE 无 VM"（标 `aborted`）、"PVE 有 VM、DB 无 run"（仅 HMAC 有效且绑定 vmid 对得上、且超期才回收）、"ISO 残留"（按 runID 正则清理）、"lease 过期且 VM 仍在"（先置 `unreachable`，证明 owner 死后 adopt teardown 并置 `done`+`lost`，否则保留现场）；周期 reaper 复用 v1 的三级证据。
- `doTeardown` 顺序固定为 shutdown → destroy → 销毁证明 → ISO 删除；两段各自记事件，任一失败都不跳过另一段。

### 25.7 迁移割接与升级

- 割接顺序固定：先停用 v1 的 launchd/cron/supervisor → 隔离状态目录与 HMAC key（v3 用新 key）→ 清空/确认 900–999 无 v1 遗留 VM → 起 v3 server。v1 与 v3 不得共享同一状态目录或同一把 key（否则旧 reap 会把 v3 正在跑的 VM 当孤儿销毁）。
- 备份：`deploy/lxc` 提供 systemd timer，每天 `sqlite3 .backup` + 归档/账本/HMAC key rsync，保留 30 天，权限 0700/0600，失败必须 `OnFailure` 告警；恢复演练必须包含"写事务进行中备份 → 恢复后 `PRAGMA integrity_check` 通过 → key fingerprint 一致"。
- 归档 GC：保留期 30 天 + 磁盘水位，超限先删最旧成功归档；被引用/失败现场的 `steps/*.log` 不删。
- 升级：`schema_version` 表 + `pve-ci server migrate`；升级顺序为停服 → 打 LXC 快照 → 换二进制 → migrate → 起服 → 健康检查；失败回滚到快照与上一版二进制。一期发布前必须演练一次。

### 25.8 一期范围外（明确不做）

- 进程内/HA 调度器、定时触发与 nightly 计划：二期；一期只有手工提交与队列。
- `local` 构建后端：一期只有 `windows-ci`，控制器不执行项目构建。
- PVE API token/API transport、池/ACL、多集群、Postgres/对象存储/远程 worker 扩展 profile：二期。
- 模板自动创建/升级、非 Windows guest、MCP server、v1 历史强制导入：非目标。
- 预热的 spare VM：v3 一期不做（v1 CLI 保留）；首次 clone 冷启动计入 run 时长。
- 通知/审批、自定义角色、外部 IdP：接口预留，不实现。
- 快照密钥扫描只做 §25.1 的固定模式集，不做通用熵检测、不做豁免开关。
- DHCP 池探针：一期验收只验 thin 水位与 VMID 空闲；网关 CT 的 DHCP 由部署演练覆盖，控制器不内置探针。
