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
- 密钥扫描的豁免口径（`.gitleaks.toml`）：CI 的 gitleaks-action 扫 git 历史。测试夹具里的
  "假密钥"优先写成运行时拼接（例如 `"-----BEGIN " + "PRIVATE KEY-----"`）；确需字面量的，
  只能把 **文件路径 + 夹具字面量** 同时加进 `.gitleaks.toml` 的 allowlist（`condition = "AND"`），
  非 PEM 字面量（云 AK、token 形态）在同一文件里新增的真实密钥仍会被扫出；PEM 私钥的
allowlist 是按标记类放行的（历史夹具无法改写），所以**不要**在列出的夹具文件里粘贴真实私钥。
按文件整体放行、按行 `audit:allow` 都不是 gitleaks 的豁免手段。
GitGuardian 对连续出现的合成凭据同样会报 "Generic High Entropy Secret" / "Bearer Token"
（2026-12-21 对历史夹具报过 3 条误报），所以**新夹具一律运行时拼接**，不要指望第三方平台
认得 `.gitleaks.toml` 的 allowlist。
  提交夹具或本文件后验证：`gitleaks dir` 会扫工作区（包括 `.superpowers/` 等 git-ignored
  scratch），要在 `git archive` 导出的树副本上跑；要覆盖历史提交用
  `gitleaks git --log-opts "--no-merges --first-parent main..HEAD"`：

  ```sh
  tmp=$(mktemp -d) && git archive HEAD | tar -x -C "$tmp" \
    && (cd "$tmp" && gitleaks dir . --config .gitleaks.toml) && rm -rf "$tmp"
  gitleaks git --log-opts "--no-merges --first-parent main..HEAD"
  ```

## 约定

- 破坏性动作（销毁 VM、删 ISO、回收）必须有"意图先写后执行"的事件与执行前复核。
- 失败分类要可核对：断言失败（test_failed）与 infra 失败分开，只有 `build_infra_failed` 有重试预算。
- 与宿主的交互只新增白名单动词，并同时更新 `deploy/pve-host/pve-ci-host` 与 Go 侧动词表（契约测试会比对）。
- 提交信息用 Conventional Commits；PR 描述写清做了什么、怎么验证、风险与回滚。

## main 分支的保护规则

`main` 上启用了分支保护，规则与后果：

- 进 `main` 要走 PR：需要 `test` 与 `secrets` 两个检查通过（不要求额外审批人数，作者可以自己合）。
- 禁止强推、禁止删除分支——已发布的 tag 与提交历史不会因为一次 `--force` 而错位。
- 讨论未解决时不能合并（`required_conversation_resolution`）。
- `enforce_admins` 关闭：仓库管理员保留直推能力，只作为事故处置的后门（比如 CI 自身挂了要救火），
  日常改动一律走 PR。用它绕过评审不算紧急处置。
- 这些设置只能在 GitHub 网页或 `gh api .../branches/main/protection` 改，改动本身要能被解释：
  放宽任何一条都在 PR 里写清原因。
- `.github/CODEOWNERS` 标出每块的归属，但它目前**不是门禁**：`require_code_owner_reviews` 关着，
  审批人数是 0，所以 owner 不批也能合。把它变成硬门禁要同时把审批人数设成 >=1，而单人仓库那样做
  会把自己锁死（作者不能批准自己的 PR）——等有第二个 contributor 再开，别提前上。

## 前端/UI

内嵌 UI 是只读视图，数据只走 HTTP API（角色校验与脱敏同一出口）；不引入额外前端构建链。
