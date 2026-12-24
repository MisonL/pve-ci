# preflight id → 动作（v1 本地流程）

**适用范围**：只有 v1 本地流程（`pve-ci run --ci-file <ci.json>`，状态目录里是本地 ledger）需要先跑
`pve-ci preflight`。v3 server 模式的开场检查用 `pve-ci clusters` / `pve-ci capacity` /
`pve-ci run list --project <p>`，别用本表。

**server 拓扑下的必然失败**：preflight 直接对宿主执行动词，而 v3 生产只把动词开在控制器到宿主的
`pve-ci@host` 强制命令通道（`command="sudo /usr/local/sbin/pve-ci-host"`）上。在工作站或任何用
别的账号直连宿主的场合跑它，会 exit 40 并报 `bash: line 1: pvesh-get: command not found`
（`ssh`/`template`/`storage-vm`/`thin-water`/`hmac-key`/`log-mirror` 随之全 fail）。这是拓扑如此，
不是环境坏了：不要按下面的 `ssh`/`storage-iso` 行去查别名、keyrefresh 或挂载，改走 server 开场检查。

| id | 失败动作 |
|---|---|
| ssh | v1：跑 pve-ci-keyrefresh；仍失败查 SSH 别名与网络。（server 模式里这条 fail 属预期，见上方说明） |
| pve-version | 确认 PVE 未被大版本升级；版本漂移先人工核对再跑 |
| template | 跑 pve-ci template verify 看逐项；模板问题阻断，不得绕过 |
| storage-vm | 查 pvesm status；存储 inactive 属运维事故 |
| storage-iso | 查 hdd 挂载与可写；probe 删除失败查目录权限 |
| thin-water | ≥70 告警、≥80 停止新建、≥90 中止；等水位回落或扩容 |
| lock-lease | mode=attach/queue：等待现有 run，不要强抢锁 |
| vmid-free | 空闲 vmid 不足：先 reap 预览+执行，或等现有 run 结束 |
| build-chain | 缺工具按提示安装：控制器侧 bash/go/ssh，macOS 另需 hdiutil，Linux 需 xorriso 或 genisoimage 之一（构建本身在 Windows 构建机，不在这里检查 go-winres/shasum） |
| repo | ci.json 文件读取或 JSON 语法/结构解析失败：检查文件路径与 JSON 格式；这里只做解析，不接 schema 字段校验 |
| identity | 当前代码恒为 `skipped`，仅预留 post-build 复核，尚未接入 identity 检查 |
| backup-window | 落在 ci 配置 backupWindow 里登记的 vzdump 窗口内拒跑（未配置＝不限制，支持逗号分隔与跨零点窗口）：等备份完成 |
| backup-lock | 有 vzdump 在跑：等待收敛 |
| host-clock | 时钟偏差 >120s：先校时 |
| hmac-key | reap-hmac.key 缺失/尺寸错/权限不对（要求 0600、属主为运行用户、32 字节）：无历史状态时可在线运行一次 pve-ci 生成；已有 ledger/cache/db 历史时会拒绝铸造新 key，应从备份恢复 <stateDir>/reap-hmac.key，再按提示 chmod/chown |
| log-mirror | mirrorRoot 不可写/读回不符：mirrorRoot 必须等于 ISO 存储目录（storage.cfg 的 path），检查挂载与权限；修好前 run 的耐久镜像缺失 |
