# Changelog

本项目遵循 Keep a Changelog 与 SemVer。

## [Unreleased]

### Added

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

### Changed

- 端到端在真实 PVE + Windows 模板上跑通：verdict `passed`、teardown 销毁与 ISO 删除均在账本留痕。

- launchd 任务现在显式渲染工具链 PATH，并在无 tty 的调度会话里
  通过 `ssh-agent.sh` 用口令文件载入密钥；此前最小 PATH 与空 agent 会让 precheck 或 reap 在后台失败。
- verdict 的 `timings.boot`（`qm start` → QGA 就绪）与 `timings.teardown`（`teardown_started` →
  销毁证明，含重试前清理）不再恒为 0。
