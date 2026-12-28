# PVE 宿主与 Windows 构建机准备

pve-ci v3 一期除控制器 LXC（见 `deploy/lxc/install.md`）外，还要准备两类机器：

- PVE 宿主：装受限 wrapper（`pve-ci-host`）+ sudoers + `authorized_keys`，加一条到测试网的静态路由。
- Windows CI 构建机（`windows-ci` 构建后端）：专用非管理员账户 + OpenSSH + 控制器公钥。

## PVE 宿主

1. 安装 wrapper（root:root 0755），并编辑开头的部署常量：

   ```sh
   install -m 0755 deploy/pve-host/pve-ci-host /usr/local/sbin/pve-ci-host
   ```

   | 常量 | 取值 |
   | --- | --- |
   | `TEMPLATE_VMID` | 必须等于 `ci.json`（v1）/ `default.json`（server 模式）的 `vmid.template` |
   | `ISO_STORAGE` / `THIN_STORAGE` / `THIN_POOL` | 与 `storage.iso` / `storage.thin` 及底层 VG/LV 一致 |
   | `MIRROR_ROOT` | 必须等于 `storage.iso` 的 dir 存储 `path`（`pvesm path <id>:iso/x.iso` 落在它下面），见 `deploy/lxc/install.md` §0 |
   | `CI_NET` / `CI_GATEWAY` | 测试网网段与网关 CT 管理口（`exposure-probe` 的正向对照用） |

2. sudoers 与公钥：

   ```sh
   install -m 0440 -o root -g root deploy/pve-host/sudoers.pve-ci /etc/sudoers.d/pve-ci
   ```

   sudoers 含 `Defaults:pve-ci env_keep += "SSH_ORIGINAL_COMMAND"` 与 `!use_pty`，缺了前者 wrapper
   只会报 `missing verb`。把控制器公钥（控制器上 `/var/lib/pve-ci/id_ed25519.pub`）装到
   `~pve-ci/.ssh/authorized_keys`（`.ssh` 0700、文件 0600），格式照 `deploy/pve-host/authorized_keys.example`：
   `command="sudo /usr/local/sbin/pve-ci-host",restrict,from="<控制器地址>"`。

3. 路由：装 `deploy/network/host/pve-ci-route.service` 到 `/etc/systemd/system/`，
   `systemctl daemon-reload && systemctl enable --now pve-ci-route.service`（见 `deploy/lxc/install.md` §9）。

4. 自检：以 root 在宿主上跑 `bash deploy/pve-host/selftest.sh [vmid]`（默认 950，需 `python3`）。
   它覆盖 wrapper 各动词正/负向、sudoers `env_keep` 链路、镜像/ISO 临时文件往返（文件名带时间戳，
   正常/异常退出都会清理）。selftest 里的 `exposure-probe` 只有「网段外 IP 被拒」一条；缺路由的
   失败关闭由 Go 契约测试覆盖（`internal/pvetransport/scripts_contract_test.go` 的
   `no-route-fails-closed`）。脚本也可以经 stdin 喂给 `bash -s`——sudoers 检查的 wrapper 调用已
   重定向 stdin（行式动词不关 stdin 会被 wrapper 读走余下的脚本）。

## Windows 构建机（`build.windowsCI`）

配置字段见 `deploy/lxc/config.example.json` 的 `build.windowsCI`。

- 账户：专用**非管理员**账户（示例 `svc-ci`），只需要能写 `remoteRoot`（示例 `C:\ci\runs`）。
- OpenSSH Server：装 Windows OpenSSH Server 并把 sshd 端口设为 `build.windowsCI.port`（示例 8165）。
- 公钥：控制器使用的 key 的公钥（默认与宿主同一把 `/var/lib/pve-ci/id_ed25519.pub`，也可给构建机
  单独一把并填 `build.windowsCI.identityFile`——单独一把时建议命名 `/var/lib/pve-ci/id_ed25519_build`，
  与宿主 key 分开轮换）装到 `svc-ci` 的
  `%USERPROFILE%\.ssh\authorized_keys`，收紧 ACL 只留 SYSTEM/Administrators/`svc-ci`。
  非管理员账户不会读取 `administrators_authorized_keys`——放那里登录不成立。
- `known_hosts`：在控制器上 `ssh-keyscan -p 8165 -t ed25519 <build-host> >> /etc/pve-ci/known_hosts`
  （或用单独的 `build.windowsCI.knownHosts` 文件——建议命名 `/etc/pve-ci/known_hosts_build`，
  与宿主主机键分开；两种文件都在 `/etc/pve-ci/` 下，随备份集一起收录）。
- 工具：Go、Git Bash（`gitBashDir` 指到安装目录，如 `C:\Program Files\Git`）、Python、`shasum`
  （Git Bash 自带）。构建步骤显式设置 PATH，不依赖交互式会话。
- 边界：构建机不持有 PVE 凭据；每轮独立目录 `C:\ci\runs\<runId>`，用完清理、不跨轮复用；同机串行。
- 网络模式：`networkMode` 为 `lan`（默认）或 `nat`；`firewallMode` 为 `off`（默认）或 `allowlist`。
  防火墙由运维在构建机上按该模式手工配置（控制器不代配）：`lan` + `off` 时同网段主机可直接访问
  构建机 SSH，残余风险与隔离建议见 `SECURITY.md`「已知残余风险」。
