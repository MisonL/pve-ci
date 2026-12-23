# Windows 模板构建（`scripts/guestbuild/` + `scripts/hostbuild/`）

pve-ci 每次 run 都从模板 VM（`vmid.template`，示例 899）克隆测试机。这份 runbook 说明模板
怎么从一份 Windows 11 ISO 构建出来：回答盘、供给盘、模板内脚本各管什么，哪些占位值必须在
构建前替换。模板构建不在 `pve-ci` CLI 里（一次性人工流程），脚本只是一步步的执行件。

## 文件

| 文件 | 作用 |
| --- | --- |
| `hostbuild/ci-answer.xml` | Windows 安装期答案（`windowsPE`/`specialize`）：UEFI 分区（EFI 300M + MSR 16M + NTFS）、镜像索引 4 = Windows 11 Pro、virtio-win-guest-tools 与 `vioscsi` 驱动安装 |
| `hostbuild/make-ci-answer.sh` | 把 `ci-answer.xml` 打成 `ci-answer.iso`（根目录只有 `autounattend.xml`） |
| `hostbuild/make-provision-iso.sh` | 生成 `ci-provision.iso`（卷标 `CI-PROVISION`）：`scripts/guestbuild/ci-unattend.xml.tmpl`（渲染 `__PASS__`）+ `SetupComplete.cmd` + `scripts/guest/watchdog.ps1`；根目录不得有 `autounattend.xml` |
| `guestbuild/ci-unattend.xml.tmpl` | 克隆后首启的 `oobeSystem` 答案：重建本地管理员 `ciadmin`（口令 = 构建时环境变量 `CI_PASS`）、中文区域、时区 |
| `guestbuild/SetupComplete.cmd` | 克隆首启（SYSTEM，登录前）：建 `C:\ci\{logs,evidence}`、注册每 10 分钟的 `pve-ci-watchdog` 计划任务、写 `C:\ci\setupcomplete.ok` |
| `guestbuild/pre-sysprep.ps1` | 模板构建 Step 6：校验 `C:\ci` 里供给三件套的 SHA-256、归位 `SetupComplete.cmd` 到 `%WINDIR%\Setup\Scripts`、凭据自查、BitLocker 必须 FullyDecrypted、`sysprep /generalize`（看门狗 + 按 setuperr 点名的 Appx 包定向清理重试，最多 3 次）；结果写 `C:\ci\pre-sysprep.json` |
| `guestbuild/finalize.ps1` | 模板构建 Step 5：NTP 多源、跑 `fw.ps1`、关 Windows Update 服务、凭据面断言、删除构建期 `ciadmin`（克隆首启由 `ci-unattend.xml` 重建）、ReTrim；结果写 `C:\ci\finalize.json` |
| `guestbuild/fw.ps1` | 防火墙 D2：三 profile 入站 Block/出站 Allow、关文件共享/网络发现/远程协助/WinRM/WMI 规则组、禁 LanmanServer、关 LLMNR/NetBIOS、出站阻断办公网高危端口（445/135/139/3389/5985/137/138/5355）、RDP 关；结果写 `C:\ci\fw.json` |
| `guestbuild/wu.ps1` | 补丁循环（仅模板构建期）：设 WinHTTP/WinINET 代理后多次扫描/下载/安装，需要重启时返回 3010 |

## 构建前必须替换的占位值

脚本里没有真实内网地址；下面是占位，构建模板前按环境改（都在脚本顶部、一眼可见）：

| 位置 | 占位值 | 换成什么 |
| --- | --- | --- |
| `guestbuild/wu.ps1` | `203.0.113.20:7890` 与旁路表 | 出网代理地址；能直连外网时把这四行代理设置删掉/留空 |
| `guestbuild/finalize.ps1` | NTP 对等体里的 `192.0.2.254` | 管理网时间源（与 `ntp.aliyun.com`、`time.windows.com` 并列） |
| `guestbuild/fw.ps1` | 出站阻断规则的 `RemoteAddress "192.0.2.0/24"` | 你的管理网段：测试 VM 不该能打到管理网的高危端口 |
| `hostbuild/ci-answer.xml` | `/IMAGE/INDEX` = 4、`Windows 11 Pro` | 与你用的 Windows ISO 的 `install.wim` 索引/名称一致（`dism /Get-WimInfo`） |
| 构建命令的环境变量 `CI_PASS` | 无默认 | 克隆首启 `ciadmin` 的口令；只在生成 provision ISO 时经环境传入，不落仓库 |

镜像里的 `virtio-win-guest-tools.exe` 与 `vioscsi\2k25\amd64\vioscsi.inf` 路径要求挂的
virtio-win ISO 版本与目录布局一致（`virtio-win-*.iso` 根目录有 `vioscsi` 子目录时）。

## 步骤

`ci-answer.sh` / `make-provision-iso.sh` 用 `hdiutil makehybrid`，**只能在 macOS 上跑**；
Linux 上要用等价的 `xorriso` / `genisoimage`（UDF + Joliet）或在另一台 macOS 上先打好两份 ISO。

1. 在 macOS 上打两份 ISO（口令走环境变量，别写进命令行历史/脚本）：
   ```sh
   scripts/hostbuild/make-ci-answer.sh /tmp/ci-answer.iso
   CI_PASS='<口令>' scripts/hostbuild/make-provision-iso.sh /tmp/ci-provision.iso
   ```
   两条命令都会打印 ISO 及各成员文件的 sha256，留作对账。
   `ci-provision.iso` 里的 `ci-unattend.xml` 含**明文** `CI_PASS`：按密钥对待（0600 保存，
   别进仓库/群聊，用完即删）。
2. 在 PVE 上建 VM（EFI、virtio-scsi、示例 2 vCPU / 4 GiB / 40 GiB、Windows 11 机型），挂
   安装 ISO + virtio-win ISO + `ci-answer.iso` 启动安装；安装结束用 `ciadmin` 登录。
3. 把模板内脚本（`wu.ps1`、`fw.ps1`、`finalize.ps1`、`pre-sysprep.ps1`）与供给三件套
   （`ci-unattend.xml`、`SetupComplete.cmd`、`watchdog.ps1`，从 `ci-provision.iso` 拷出）
   复制到 `C:\ci\`；`pre-sysprep.ps1` 会把三件套的 sha256 写进 `C:\ci\pre-sysprep.json`，与
   第 1 步打印值对账。
4. 需要补丁时以 SYSTEM 跑 `wu.ps1`（返回 3010 就重启再跑），直到无需重启。
5. 以 SYSTEM 跑 `finalize.ps1`（Step 5），确认 `C:\ci\finalize.json` 里 `ciadmin_removed=true`。
6. 从 VM 配置里卸下安装答案 CD 与 virtio-win CD（`qm set <vmid> --delete ide2 --delete …`），
   再以 SYSTEM 跑 `pre-sysprep.ps1`（Step 6）：它调 `sysprep /generalize /shutdown`。判据是
   `Sysprep_succeeded.tag` 存在且 `Panther\setupact.log` 有 `Successfully created tag file`；
   失败先读 `C:\ci\pre-sysprep.json` 与 `setuperr.log`（BitLocker 未解密会明确报错）。
7. 把该 VM 转成模板（`qm template <vmid>`），并把同一个 VMID 写进两处（必须一致，否则
   `preflight` 在宿主侧被 wrapper 拒）：
   - `deploy/pve-host/pve-ci-host` 的 `TEMPLATE_VMID`（以及 `ISO_STORAGE`、`THIN_STORAGE`、
     `MIRROR_ROOT`）
   - 控制器 `ci.json` / `config.example.json` 的 `vmid.template`
