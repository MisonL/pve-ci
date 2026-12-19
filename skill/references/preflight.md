# preflight id → 动作

| id | 失败动作 |
|---|---|
| ssh | 跑 pve-ci-keyrefresh；仍失败查 SSH 别名与网络 |
| pve-version | 确认 PVE 未被大版本升级；版本漂移先人工核对再跑 |
| template | 跑 pve-ci template verify 看逐项；模板问题阻断，不得绕过 |
| storage-vm | 查 pvesm status；存储 inactive 属运维事故 |
| storage-iso | 查 hdd 挂载与可写；probe 删除失败查目录权限 |
| thin-water | ≥70 告警、≥80 停止新建、≥90 中止；等水位回落或扩容 |
| lock-lease | mode=attach/queue：等待现有 run，不要强抢锁 |
| vmid-free | 空闲 vmid 不足：先 reap 预览+执行，或等现有 run 结束 |
| build-chain | 缺工具按提示安装（bash/go/python3/go-winres/shasum/hdiutil/ssh/scp） |
| repo | ci.json 文件读取或 JSON 语法/结构解析失败：检查文件路径与 JSON 格式；这里只做解析，不接 schema 字段校验 |
| identity | 当前代码恒为 `skipped`，仅预留 post-build 复核，尚未接入 identity 检查 |
| backup-window | 周日 05:00±30m 拒跑：等备份完成 |
| backup-lock | 有 vzdump 在跑：等待收敛 |
| host-clock | 时钟偏差 >120s：先校时 |
| hmac-key | reap-hmac.key 缺失/尺寸错：无历史状态时可在线运行一次 pve-ci 生成；已有 ledger/cache/db 历史时会拒绝铸造新 key，应从备份恢复 <stateDir>/reap-hmac.key，并检查权限 |
| log-mirror | 镜像根不可写/读回不符：检查 <pve-data-mount> 挂载与 hdd 存储，修好前 run 的耐久镜像缺失 |
