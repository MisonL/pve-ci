# Changelog

本项目遵循 Keep a Changelog 与 SemVer。

## [Unreleased]

### Added

- （开发中）pve-ci v1：PVE 一次性 Windows VM 回归流水线。
- 调度资产（`deploy/scheduler/`）：nightly/reap 触发链、`ssh-agent.sh`（无 tty 时用口令文件载入 SSH key）、
  `watch-alerts.sh` 告警投递、cron 与 launchd 模板；Orca automations 作为可选适配器（`deploy/adapters/orca.md`）。
  2026-12-15 launchd 下完整链 run `20261215T083543-demoapp-koi9` passed（9/9 步、teardown 完整）。

### Changed

- 端到端真机首绿（2026-12-15，run `20261214T205126-demoapp-i9w1`）：9/9 步通过，
  verdict `passed`、teardown 销毁与 ISO 删除均在账本留痕；timings 实测 build 2s、
  steps 183s（当时 `boot`/`teardown` 尚未单独计时，现已补齐，见下）。

- launchd 任务现在显式渲染工具链 PATH（含 `$GOPATH/bin` 的 go-winres），并在无 tty 的调度会话里
  通过 `ssh-agent.sh` 用口令文件载入密钥；此前最小 PATH 与空 agent 会让 precheck 或 reap 在后台失败。
- verdict 的 `timings.boot`（`qm start` → QGA 就绪）与 `timings.teardown`（`teardown_started` →
  销毁证明，含重试前清理）不再恒为 0。
