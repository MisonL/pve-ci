# Changelog

本项目遵循 Keep a Changelog 与 SemVer。

## [Unreleased]

### Added

- （开发中）pve-ci v1：PVE 一次性 Windows VM 回归流水线。

### Changed

- 端到端真机首绿（2026-12-15，run `20261214T205126-demoapp-i9w1`）：9/9 步通过，
  verdict `passed`、teardown 销毁与 ISO 删除均在账本留痕；timings 实测 build 2s、
  steps 183s（`boot`/`teardown` 两项尚未单独计时，恒为 0）。
