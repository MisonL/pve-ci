# pve-ci guest: 互斥编排。holder 必须真正持锁（initialOwner=true + WaitOne），90s 自毁；
# 被测进程期望 exit 1（检测到另一实例）。exit 0=编排成功 / 1=编排失败（与测试结果区分）。
$ErrorActionPreference = "Stop"
$holderScript = @'
$m = New-Object System.Threading.Mutex($true, "Global\DemoAppUninstaller_DemoLoginSelfTest")
if (-not $m.WaitOne(0)) { exit 1 }
Set-Content "C:\ci\holder.pid" $PID
Start-Sleep -Seconds 90
$m.ReleaseMutex()
'@
$b64 = [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($holderScript))
$holder = Start-Process powershell -ArgumentList "-NoProfile","-ExecutionPolicy","Bypass","-EncodedCommand",$b64 -PassThru
$deadline = (Get-Date).AddSeconds(20)
while (-not (Test-Path "C:\ci\holder.pid") -and (Get-Date) -lt $deadline) { Start-Sleep -Milliseconds 200 }
if (-not (Test-Path "C:\ci\holder.pid")) {
  if (-not $holder.HasExited) { Stop-Process -Id $holder.Id -Force }
  exit 1
}
# 确认锁对第三方可见（新建 Mutex 打不开 = 不存在；能打开但 WaitOne(0)=false = 被持有）
try {
  $probe = [System.Threading.Mutex]::OpenExisting("Global\DemoAppUninstaller_DemoLoginSelfTest")
  $own = $probe.WaitOne(0)
  if ($own) { $probe.ReleaseMutex(); exit 1 }
  $probe.Dispose()
} catch { exit 1 }

& "C:\ci\test-amd64.exe" -s -log "C:\ci\logs\mutex.log"
$testExit = $LASTEXITCODE
Stop-Process -Id $holder.Id -Force -ErrorAction SilentlyContinue
$waitKill = (Get-Date).AddSeconds(10)
while (-not $holder.HasExited -and (Get-Date) -lt $waitKill) { Start-Sleep -Milliseconds 200 }
Remove-Item "C:\ci\holder.pid" -Force -ErrorAction SilentlyContinue
if ($holder.HasExited -ne $true) { exit 1 }
if ($testExit -ne 1) { exit 1 }
exit 0
