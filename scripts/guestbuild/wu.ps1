# pve-ci 模板构建：Windows Update 补丁循环（构建机专用，SYSTEM via QGA）
# 行为：启用服务与代理 → 多次 USO 扫描/下载/安装 → 需要则返回 3010/reboot 提示由控制器重启
param([switch]$ComOnly)

$ErrorActionPreference = "SilentlyContinue"
$log = "C:\ci\wu.log"
New-Item -ItemType Directory -Force -Path C:\ci | Out-Null
function Log($m) { Add-Content $log ("[{0}] {1}" -f (Get-Date -Format o), $m) }

# WinHTTP + WinINET 代理（办公网出网）；直连可用时留空不影响
netsh winhttp set proxy 203.0.113.20:7890 "localhost;127.0.0.1;.example.internal" | Out-Null
$k = "HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings"
Set-ItemProperty $k ProxyEnable 1; Set-ItemProperty $k ProxyServer "203.0.113.20:7890"
Set-ItemProperty $k ProxyOverride "localhost;127.0.0.1;.example.internal"

foreach ($svc in "wuauserv","UsoSvc","BITS","CryptSvc","TrustedInstaller","WaaSMedicSvc","DoSvc") {
  Set-Service -Name $svc -StartupType Manual -ErrorAction SilentlyContinue
  Start-Service $svc -ErrorAction SilentlyContinue
}
Log "services started"

if ($ComOnly) {
  Log "com-only mode: skip USO rounds"
} else {
$uso = "$env:SystemRoot\System32\UsoClient.exe"
for ($round = 1; $round -le 3; $round++) {
  Log "round $round scan"
  & $uso StartScan 2>$null
  Start-Sleep -Seconds 90
  & $uso StartDownload 2>$null
  Start-Sleep -Seconds 180
  & $uso StartInstall 2>$null
  Start-Sleep -Seconds 240
}
}

# 是否仍有待重启/待装补丁
$pendingReboot = $false
if (Test-Path "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Component Based Servicing\RebootPending") { $pendingReboot = $true }
$pfro = (Get-ItemProperty "HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager" -Name PendingFileRenameOperations -ErrorAction SilentlyContinue).PendingFileRenameOperations
if ($pfro) { $pendingReboot = $true }
$installed = (Get-HotFix | Sort-Object InstalledOn -Descending | Select-Object -First 5 | ForEach-Object { "$($_.HotFixID)@$($_.InstalledOn)" }) -join ","
Log "uso pendingReboot=$pendingReboot hotfixes=$installed"

# COM 兜底：USO 常静默跳过 Defender/安全平台类更新，用 Microsoft.Update.Session 补齐
$comPending = -1
try {
  $sess = New-Object -ComObject Microsoft.Update.Session
  $srch = $sess.CreateUpdateSearcher()
  $res = $srch.Search("IsInstalled=0 and Type='Software'")
  $comPending = $res.Updates.Count
  Log "com search pending=$comPending"
  if ($comPending -gt 0) {
    $coll = New-Object -ComObject Microsoft.Update.UpdateColl
    foreach ($u in $res.Updates) {
      if (-not $u.EulaAccepted) { $u.AcceptEula() | Out-Null }
      $coll.Add($u) | Out-Null
    }
    $dl = New-Object -ComObject Microsoft.Update.Downloader
    $dl.Updates = $coll
    $dr = $dl.Download()
    Log "com download result=$($dr.ResultCode) hresult=$($dr.HResult)"
    $inst = New-Object -ComObject Microsoft.Update.Installer
    $inst.Updates = $coll
    $ir = $inst.Install()
    Log "com install result=$($ir.ResultCode) hresult=$($ir.HResult) rebootRequired=$($ir.RebootRequired)"
    if ($ir.RebootRequired) { $pendingReboot = $true }
    $res2 = $srch.Search("IsInstalled=0 and Type='Software'")
    $comPending = $res2.Updates.Count
    Log "com search after pending=$comPending"
  }
} catch {
  Log "com error=$($_.Exception.Message)"
}

Log "FINAL pendingReboot=$pendingReboot comPending=$comPending"
if ($pendingReboot) { exit 3010 } else { exit 0 }
