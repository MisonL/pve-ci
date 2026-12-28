# 文档地图

按"你要做什么"取，不按目录取。内容以代码为准；发现文档与实现不一致，按 `CONTRIBUTING.md` 的
口径当 bug 处理（改文档或改代码，别两边都留着）。

## 用法与运维

| 文档 | 给谁 | 里面有什么 |
| --- | --- | --- |
| `../README.md` | 第一次接触的人 | 是什么、装哪、快速开始（server 模式优先）、命令表、最常踩的三条口径 |
| `usage.md` | 项目维护者、提交者、agent | 角色矩阵、新项目接入七步（含每步判据）、退出码、只读 Web UI、现场保留门禁 |
| `v1-legacy.md` | 还在跑 v1 的机器 | 已退休的本地流程：前置、`preflight` 为何在工作站必失败、v1 动词一览、与 `ci.db` 的关系 |
| `operations.md` | 值班的运维 | 每天看什么、备份的判据、串行 lane 的含义、版本与契约、凭据轮换、残余风险 |
| `../SECURITY.md` | 报告问题的人 / 做安全评审的人 | 私密报告渠道、受支持版本、产物校验、部署边界、已知残余风险 |
| `../skill/SKILL.md` | 给 agent 装的工作手册 | 开场协议、路由表、禁则；`references/` 是排错与踩坑细节 |

## 部署（runbook 的唯一出处）

| 文档 | 覆盖 |
| --- | --- |
| `../deploy/lxc/install.md` | 控制器 LXC：装二进制与单元、TLS、bootstrap 账号、备份、升级与回滚、卸载 |
| `../deploy/lxc/README.md` | LXC 部署资产一览（单元、脚本、配置示例） |
| `../deploy/pve-host/README.md` | PVE 宿主：受限 `pve-ci-host` wrapper、sudoers、网络桥与隔离 |
| `../deploy/network/` | 测试网与网关的 nftables/dnsmasq/路由资产（由 `TestNetworkAssetsContract` 固定） |
| `../scripts/guestbuild/README.md` | Windows 模板 VM 的构建 runbook |
| `../examples/README.md` | 示例项目 `hello-win` 与 `ci.json` 各字段含义 |
| `../scripts/social-preview.sh` | 仓库首屏图（GitHub Social preview）的生成脚本；产物在 `assets/social-preview.png`，GitHub 只能网页上传 |

## 设计与验收（历史，不是现行口径）

| 文档 | 状态 |
| --- | --- |
| `superpowers/specs/2026-12-15-pve-ci-v3-architecture-design.md` | implemented（一期范围已落地；二期项在文档里标注为后续） |
| `superpowers/plans/2026-12-16-pve-ci-v3-phase1.md` | implemented（一期实施计划，含任务台账） |
| `../deploy/lxc/acceptance-phase1.md` | 一期真机验收记录（正向、负向矩阵、崩溃接管、备份恢复、升级回滚）+ §7 残余风险表 + §8/§9 两轮补验 |

## 过程记录（含未收口项，不是历史归档）

| 文档 | 内容 |
| --- | --- |
| `process/2026-12-28-host-wedge-retro.md` | 2026-12-26 宿主卡死事件复盘：时间线、根因、pve-ci 侧表现与行动项（宿主 `hostsrv.slice` 残留风险、`queueDeadline` 余量、是否发版三项待决策） |

设计与计划文档保留原样是为了看"当初为什么这么定"，不代表当前行为；当前行为以代码、
`CHANGELOG.md` 与上面几份手册为准。一期**服务端内没有**调度器、多集群、配额、OIDC、webhook/SSE
推送（设计文档里属于二期），别按文档字面去找这些能力。定时跑回归靠的是随部署装的
systemd timer（`deploy/lxc/pve-ci-nightly.timer`，见 install.md §4.2），不是服务端内建调度。
