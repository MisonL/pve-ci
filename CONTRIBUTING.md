# Contributing

欢迎 issue 和 PR。改动请小而聚焦：一个 PR 只做一件事，行为变更带测试。

## 开发

```sh
go version            # Go 1.27+
make build            # dist/pve-ci
go test ./...
```

- 先写失败测试，再写实现（TDD）。修 bug 先补能复现的测试。
- 提交前跑：`gofmt -l .`（必须空）、`go vet ./...`、`go test ./...`、`scripts/audit-generic.sh`。
- 不提交真实内网地址/主机名/公司数据；测试夹具用 TEST-NET（192.0.2.0/24、198.51.100.0/24）
  或占位路径。审计脚本命中时优先改夹具，确属样本的用行尾 `// audit:allow` 并说明原因。
- 密钥、`.env`、`*.local.json`、数据库、备份、`dist/` 不进仓库。
- 密钥扫描不加豁免：CI 的 gitleaks-action 只扫提交区间，测试夹具里的"假密钥"必须写成运行时
  拼接（例如 `"-----BEGIN " + "PRIVATE KEY-----"`），不要新增 `.gitleaks.toml`——按文件路径豁免
  是整文件放行，按行豁免会掩盖同一文件后面的真密钥。早期历史里仍有被改写前的合成夹具，
  整段历史 `gitleaks detect` 会报旧提交；要验当前树用 `git ls-files` 导出副本再 `gitleaks dir`。

## 约定

- 破坏性动作（销毁 VM、删 ISO、回收）必须有"意图先写后执行"的事件与执行前复核。
- 失败分类要可核对：断言失败（test_failed）与 infra 失败分开，只有 `build_infra_failed` 有重试预算。
- 与宿主的交互只新增白名单动词，并同时更新 `deploy/pve-host/pve-ci-host` 与 Go 侧动词表（契约测试会比对）。
- 提交信息用 Conventional Commits；PR 描述写清做了什么、怎么验证、风险与回滚。

## 前端/UI

内嵌 UI 是只读视图，数据只走 HTTP API（角色校验与脱敏同一出口）；不引入额外前端构建链。
