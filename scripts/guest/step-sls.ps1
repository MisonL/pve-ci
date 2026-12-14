# pve-ci guest: 正式构建的 SLS 回传步骤（CI 不得向生产 logstore 写入）
# 正式 exe（serviceName=DemoLogin）会真的把运行记录 WebTracking 到生产 SLS；
# Task 12 的 SLS_LOGSTORE 通道尚未落地前，本步骤在 guest 内临时封出站 443，
# 让上传按设计失败并留一条警告，跑完移除规则。
# exit = UninstallDemoApp.exe 的退出码
param(
  [string]$Exe = "C:\ci\UninstallDemoApp.exe",
  [string]$LogPath = "C:\ci\logs\r4.log"
)
$ErrorActionPreference = "Stop"
$rule = "pve-ci-no-egress"
New-NetFirewallRule -DisplayName $rule -Direction Outbound -Action Block -Protocol TCP -RemotePort 443 -Profile Any -ErrorAction SilentlyContinue | Out-Null
try {
  $p = Start-Process -FilePath $Exe -ArgumentList @('-s', '-log', $LogPath) -Wait -PassThru -NoNewWindow
  exit $p.ExitCode
} finally {
  Remove-NetFirewallRule -DisplayName $rule -ErrorAction SilentlyContinue
}
