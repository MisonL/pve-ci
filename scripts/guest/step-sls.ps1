# pve-ci guest: 正式构建的 SLS 回传步骤（CI 不得向生产 logstore 写入）
# 正式 exe（serviceName=DemoLogin）会真的把运行记录 WebTracking 到生产 SLS；
# Task 12 的 SLS_LOGSTORE 通道尚未落地前，本步骤在 guest 内临时封出站 443，
# 让上传按设计失败并留一条警告，跑完移除规则。
#
# 封锁是否生效由本步骤自证：规则装好后先跑一次 TCP 探针，能连通就 exit 3（fail-closed），
# 不把“上传有没有成功”押在 exe 的警告计数上——那条警告写入 stdout 还是 app log 取决于
# 异步启动事件与进程退出的竞争，逐轮不稳定（2026-12-15 实测出现过 0/1/2 条三种）。
#
# exit: 0 = 与 exe 一致的正常收尾；3 = 封锁失效（探针连通，可能已写生产 logstore）；
#       4 = 规则创建失败（同样按封锁失效处理）
param(
  [string]$Exe = "C:\ci\UninstallDemoApp.exe",
  [string]$LogPath = "C:\ci\logs\r4.log",
  [string]$Endpoint = "example-log-project.cn-shenzhen.log.aliyuncs.com"
)
$ErrorActionPreference = "Stop"
$rule = "pve-ci-no-egress"
$created = $false
try {
  New-NetFirewallRule -DisplayName $rule -Direction Outbound -Action Block -Protocol TCP -RemotePort 443 -Profile Any -ErrorAction Stop | Out-Null
  $created = $true
} catch {
  Write-Error ("创建出站封锁规则失败，拒绝在未封锁的状态下运行正式 exe：" + $_.Exception.Message)
  exit 4
}

$probe = Join-Path $PSScriptRoot "sls-probe.ps1"
$probeFile = "C:\ci\evidence\sls-probe.json"
try {
  & powershell -NoProfile -ExecutionPolicy Bypass -File $probe -Endpoint $Endpoint -Port 443 | Out-Null
  $result = Get-Content $probeFile -Raw -ErrorAction Stop | ConvertFrom-Json
  if ($result.ok) {
    Write-Error "出站 443 仍然可达（探针 ok=true）：封锁未生效，拒绝运行正式 exe"
    exit 3
  }
  # 代理会让“封 443”失效：Go 的 http 客户端会读 HTTPS_PROXY，走代理的 8080 隧道出去；
  # 直连探针被拦、exe 却上传成功，就会出现“探针 blocked 但 0 条警告”（2026-12-15 实测过一次）。
  foreach ($v in @('HTTP_PROXY', 'HTTPS_PROXY', 'http_proxy', 'https_proxy')) {
    if (Test-Path "Env:$v") {
      Write-Output ("env " + $v + " detected; cleared for the child so the 443 block applies")
      Remove-Item "Env:$v" -ErrorAction SilentlyContinue
    }
  }
  $p = Start-Process -FilePath $Exe -ArgumentList @('-s', '-log', $LogPath) -Wait -PassThru -NoNewWindow
  # 跑完再探一次，留证据：封锁是否在 exe 运行期间仍然生效
  & powershell -NoProfile -ExecutionPolicy Bypass -File $probe -Endpoint $Endpoint -Port 443 | Out-Null
  exit $p.ExitCode
} finally {
  if ($created) { Remove-NetFirewallRule -DisplayName $rule -ErrorAction SilentlyContinue }
}
