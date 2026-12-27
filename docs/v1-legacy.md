# v1 本地流程（已退休，仅存量机器）

一期之前的形态：控制机上直接放一份 `ci.json` 与 JSONL 账本，CLI 经 SSH 直连 PVE 宿主执行受限
wrapper 动词，没有 server、没有多项目、没有 Web UI。**新的部署一律走 server 模式**（见
`deploy/lxc/install.md`）；这份文档只保留给还在跑 v1 的机器，以及需要读懂旧账本的人。

v1 与 server 模式是两套时点：v1 的 JSONL 账本与 server 的 `ci.db` 之间没有搬迁，
`pve-ci server migrate` 不搬 v1 历史（`docs/operations.md` §6.4）。还在跑 v1 的机器要自己留旧账本。

## 前置

- Go 1.27+（源码构建时）。
- 一台 Proxmox VE 节点，已建好 Windows 模板 VM，并按 `deploy/pve-host/README.md` 装好受限的
  宿主 wrapper。
- 控制机（macOS 或 Linux）能经 SSH 连到该节点。

配置与凭据只落在本机，不进仓库：

```bash
mkdir -p ~/.config/pve-ci && chmod 700 ~/.config/pve-ci
$EDITOR ~/.config/pve-ci/default.json   # 集群地址、token、模板 VMID 等；权限 0600
```

## 跑一轮

```bash
dist/pve-ci preflight --json --ci-file examples/hello-win/ci.json
dist/pve-ci run --local --json --ci-file examples/hello-win/ci.json
```

`run` 直连宿主 clone VM，所以在 server 部署上（本机是控制器，或存过会话 / 设了 `PVE_CI_SERVER`）
它默认 exit 30 失败关闭——绕开 server 的归属视图会让同一台 VM 被两边认领。加 `--local` 才走这条
本地路径，与 `reap --local` 同一个口径。

`run` 的 stdout 只有一帧最终 verdict JSON（进度在 stderr），退出码与 `failureClass` 一一对应
（码表在 `skill/references/errors.md`）。取消的入口差异只存在于 v1：本地 `run` 进程收到 SIGINT
返回 130，而服务端记录的取消（`run wait` 的 `cancelled`）返回 20。

## 为什么 preflight 在工作站上必然失败

`preflight` 直连宿主执行动词。server 部署把动词开在控制器到宿主的 `pve-ci@host` 强制命令通道上，
所以在工作站跑它只会 exit 40 并报 `pvesh-get: command not found`——这是拓扑如此，不是环境故障，
不要去改 SSH、挂载或存储来"修好"它。server 模式的自检走 `info` / `capacity` / `run list`
（见 `docs/usage.md` §4）。

同理，v1 的 `pve-ci status` / `logs` / `vm destroy` / `spare provision` 读的是**本机账本**或直接销毁 VM，
在 server 部署下一律 exit 30 失败关闭并指向对应 server 动词（`preflight` / `template verify` /
`spare status` / `audit` 这类只读诊断则打一条提示，仍然可用，但结论只代表本机/宿主直连状态）。
判定的两种情形：本机是 server 宿主，或这台机器接入过 server（存着会话 / 环境里有 `PVE_CI_SERVER`）。
0.1.3 及之前只判前者，所以工作站上 `status` 会 exit 0 把陈旧账本当现状。确实要在本机跑 v1：
`pve-ci logout` 清掉保存的会话（server 连不上或会话文件损坏的时候在线 `logout` 必然失败，
加 `--offline`（0.1.3 及之前的 CLI 没有该旗标，会 exit 2）：只清本地凭据、不发请求，服务端那份会话仍会活到自己的 TTL——
要立刻作废，得等 server 恢复可达后由本人先 `pve-ci login`（或持 PAT）再 `pve-ci passwd`（需当前口令），
或管理员 `user password`/`user disable` 该账号（不能停用自己）），或 unset `PVE_CI_SERVER`。

## v1 动词一览

| 命令 | 作用 |
| --- | --- |
| `run [--local]` | 跑一轮完整回归，输出 verdict JSON；server 部署下必须显式加 `--local` |
| `status [--reconcile]` | 看当前 run/租约；`--reconcile` 收敛账本 |
| `logs --run-id <id>` | 读归档日志（默认脱敏视图） |
| `preflight` | 开跑前自检（16 项：仓库状态、PVE 版本、模板、存储水位、备份窗口、VMID 余量、锁与时钟等） |
| `precheck-wrapper` | 调度链前置：只有退出码 0 才触发真正的 run |
| `template verify` | 核对模板 VM 的驱动/防火墙/无人值守状态 |
| `spare status\|provision` | 预热 spare VM |
| `supervisor tick\|install\|uninstall` | 定时清理与告警的看护进程 |
| `audit` | 账本与归档的一致性核对 |
| `reap` | 回收泄漏的 VM/锁（`--execute` 需 scheduler 角色，见 `docs/usage.md` §6） |

macOS 上的 launchd/scheduler 资产（`deploy/scheduler/`、`deploy/launchd/`）只服务这套流程，
与 LXC server 无关，两者不要共用状态目录。`deploy/scheduler/watch-alerts.sh` 面向 v1 的
`alerts/` 目录扫描，LXC 部署默认不装它（server 模式的告警生产者见 install.md §4.1）。
