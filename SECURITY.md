# Security

## 报告问题

请通过 GitHub Security Advisories（仓库 Security -> Report a vulnerability）私下报告，
不要在公开 issue 里贴利用细节、内网地址、凭据或日志原文。收到后会先确认影响面，再一起定修复与披露时间。

## 凭据与密钥

- HMAC 密钥在 `<stateDir>/reap-hmac.key`：0600、属主 `pve-ci`；创建走临时文件 + `os.Link`，
  并发创建只会有一个赢家。权限或属主不符时直接拒绝加载。
- 本地账号口令只以 PBKDF2-SHA256（≥600k 迭代）哈希落库；会话与 PAT 只存 sha256。
- 客户端会话存在 `~/.config/pve-ci/client.json`（0600）；PAT 建议用环境变量 `PVE_CI_TOKEN` 注入。
- 日志、`/events`、`/logs`、归档与宿主镜像出口统一脱敏（token/AK/私钥块/IP/MAC/SID/用户目录）；
  `X-Archive-SHA256` 是脱敏后 tar 流的摘要，不含原文。
- 不要提交 `.env`、`*.local.json`、`reap-hmac.key`、数据库或备份。

## 部署边界

- **明文监听只允许 loopback**：`addr` 非回环时必须配 `tlsCert`/`tlsKey`，否则 server 拒绝启动。
- **单写者**：`pve-ci server` 用状态目录写锁保证只有一个实例；`user add --offline` 也持同一把锁。
- **宿主动作只走 wrapper**：客户端不得绕过 CLI 直接 `ssh`/`qm`/`pvesh`；`pve-ci-host` 白名单动词 +
  sudoers `env_keep SSH_ORIGINAL_COMMAND` 是整套约束的前提，改动 wrapper 需同步契约测试。
- **回收证据**：只有 900–999 且标记 HMAC 有效、绑定本 vmid 的 VM 才会被销毁；标记对不上时保留现场。
- **告警通道是一次命令执行**：`pve-ci-watch.service` 以 `pve-ci` 身份执行 `PVE_CI_ALERT_CMD`
  （命令串按空白切分成 argv 直接 exec，不经 shell）。它属于**运维配置**而不是用户输入：谁能写
  `/etc/pve-ci/watch.env`，谁就能让巡检每次异常时执行一条命令——所以该文件必须 0600、属主 root 或
  `pve-ci`，且不要把带凭据的 URL 写进去（`ps` 与 journal 都可能看到参数）。投递载荷只含巡检自身的
  JSON（findings/版本/备份年龄），不含 run 原文或日志内容。

## 受支持版本

| 版本 | 状态 | 安全修复 |
| --- | --- | --- |
| 最新稳定版（见 Releases 与 `CHANGELOG.md`） | 支持 | 是 |
| 上一个次版本 | 尽力 | 仅在未发布破坏性变更且修复可回填时 |
| `0.x` 的预发布（`-beta.N`） | 不支持 | 否，直接升到最新预发布或稳定版 |

0.x 阶段接口可能变（`CHANGELOG.md` 会写清影响与迁移）；契约兼容位由 `pve-ci info` 的 `contract`
与 `pve-ci skill check` 暴露，不一致时先对齐版本再排障。

## 取产物与校验

只从 GitHub Releases 取二进制，附件里带 `SHA256SUMS`：

```sh
sha256sum -c SHA256SUMS          # macOS: shasum -a 256 -c SHA256SUMS
```

`.github/workflows/release.yml` 在发布前会先建 draft、再从 Release **逐份回读**附件重算校验和，
对不上就不 publish。校验失败或附件缺失时不要"先装上试试"——按供应链事件处理：停部署、留下来源链接与
下载时间，按上面的私密渠道报告。

### 构建溯源（从 0.1.1 起）

`SHA256SUMS` 与二进制由同一条流水线产出，所以它只能证明"下载没坏"，证明不了"这字节是谁建的"。
从 `v0.1.1` 起，发布流水线在 build 之后用 OIDC 换 Sigstore 短期证书，为每份二进制签一份
SLSA build provenance attestation，存在仓库的 attestation API 里（不额外发签名文件，也不需要谁保管私钥）。
装之前多验一步：

```sh
gh auth login                                        # 或 GH_TOKEN=…
gh attestation verify ./pve-ci-<version>-<os>-<arch> \
  --repo MisonL/pve-ci \
  --signer-workflow MisonL/pve-ci/.github/workflows/release.yml \
  --deny-self-hosted-runners
```

它证明的是：这份字节的摘要，是由 `MisonL/pve-ci` 的 `release.yml` 在 GitHub 托管 runner 上产出并签发的。
边界要说清，别把它当"可信构建"：

- 只验签名链与签名人身份。`--format=json` 里 `statement.predicate` 的内容（构建参数、依赖清单）是那次
  运行自己写的，拿到 runner 上下文就能伪造——`gh attestation verify --help` 的 IMPORTANT 段就是这个意思。
  要更强的保证得用"受信构建者"（可复用 workflow），一期没有。
- 它不保证构建是密闭的：`go build` 会按 `go.mod`/`go.sum` 取模块，runner 的网络与缓存不在证明范围内。
  对可重复构建有硬要求的使用方仍应自行从源码 `make dist` 并比对字节。
- `v0.1.0` 及更早的产物**没有** attestation，那条 `gh attestation verify` 会以"找不到证明"失败——
  这是预期，不是攻击信号。需要证明请从 `v0.1.1` 起取。
- 用 `--bundle` 离线验时，命令无法确认仓库名有没有被改名或转移（见同 help）。联网验就别加这个旗标。

## 已知残余风险

- **构建机防火墙**：`build.windowsCI.firewallMode=off` 是默认值（内网专用构建机）。若构建机与其它业务
  共享 `lan`，Windows 侧必须用防火墙把监听面限制到控制机；`allowlist` 模式只提供最小放行，不防同网段内网主机。
- **共享 lan 模式**：构建机与控制机同网段时，同网段其它主机可直接访问构建机 SSH。
  隔离要求高时用 `nat`（构建机在独立 NAT 后，由控制机侧转发），或把构建机放进独立 VLAN。
- **`local` 构建后端**：一期未实现（构建总在 Windows CI 上执行），二期再评估；在此之前
  `build.windowsCI` 在 server 模式必填。
- **审计哈希链未做**：audit 表是普通行，能防误删/误改的操作依赖 SQLite 备份与外部日志，
  没有链式防篡改；需要强审计时把 `journalctl`/备份送到独立不可变存储。
- **归档脱敏的边界**：脱敏是正则规则集，非同构解析；二进制/压缩产物不会被重写。把归档贴到公开渠道前
  仍应人工确认，尤其是 `--keep-on-failure` 保留下来的现场日志。

## 升级与回滚

发布前跑 `scripts/audit-generic.sh`（禁止内部网段/路径/公司数据）、`gitleaks`、`go test ./...`。
数据库迁移只做 expand 兼容变更；升级/回滚步骤见 `deploy/lxc/install.md`。
