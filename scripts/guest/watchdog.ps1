# pve-ci guest: 兜底 watchdog（计划任务每 10 分钟）。
# 规则：存在 spare.flag 时只执行 24h 上限；否则 lease 心跳超 45 分钟 → shutdown /s /t 0（禁用 reboot——防假 CP 加载）。
$ErrorActionPreference = "SilentlyContinue"
$lease = "C:\ci\lease"
$spare = "C:\ci\spare.flag"
if (Test-Path $spare) {
  $age = (Get-Date) - (Get-Item $spare).LastWriteTime
  if ($age.TotalHours -gt 24) { shutdown /s /t 0 }
  exit 0
}
if (Test-Path $lease) {
  $age = (Get-Date) - (Get-Item $lease).LastWriteTime
  if ($age.TotalMinutes -gt 45) { shutdown /s /t 0 }
}
exit 0
