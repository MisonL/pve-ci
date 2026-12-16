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
