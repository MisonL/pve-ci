# pve-ci guest: GUI 存活探测（session 0）。启动假 CP 的 GUI，采样不退出、FindWindow 命中、kill 后等真退出。
# exit 0=存活证据齐备 / 1=失败
$ErrorActionPreference = "Stop"
$psi = New-Object System.Diagnostics.ProcessStartInfo
$psi.FileName = "C:\ci\test-amd64.exe"
$psi.Arguments = '-gui -log C:\ci\logs\gui.log'
$psi.UseShellExecute = $false
$p = [System.Diagnostics.Process]::Start($psi)
Write-Output ("pid=" + $p.Id)
$alive = $true
for ($i = 0; $i -lt 25; $i++) {
  Start-Sleep -Milliseconds 200
  $p.Refresh()
  if ($p.HasExited) { $alive = $false; break }
}
Write-Output ("alive=" + $alive)
if (-not $alive) { exit 1 }
Add-Type @'
using System; using System.Runtime.InteropServices;
public class W { [DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern IntPtr FindWindowW(string cls, string title); }
'@
$found = $false
for ($i = 0; $i -lt 75; $i++) {
  if ([W]::FindWindowW($null, $null) -ne [IntPtr]::Zero) { }
  $hwnd = [W]::FindWindowW("DemoAppUninstallerWnd", $null)
  if ($hwnd -ne [IntPtr]::Zero) { $found = $true; break }
  Start-Sleep -Milliseconds 200
}
Write-Output ("found=" + $found)
if (-not $p.HasExited) { Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue }
$deadline = (Get-Date).AddSeconds(10)
while (-not $p.HasExited -and (Get-Date) -lt $deadline) { Start-Sleep -Milliseconds 200 }
Write-Output ("exited=" + $p.HasExited)
if (-not $p.HasExited) { exit 1 }
if (-not $found) { exit 1 }
exit 0
