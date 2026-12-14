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
using System; using System.Runtime.InteropServices; using System.Text;
public class W {
  public delegate bool EnumProc(IntPtr h, IntPtr l);
  [DllImport("user32.dll")] public static extern bool EnumWindows(EnumProc cb, IntPtr l);
  [DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern int GetClassNameW(IntPtr h, StringBuilder sb, int n);
  [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr h, out uint pid);
}
'@
# 不用 FindWindowW：CharSet=Unicode 下声明带 W 的入口点会被 CLR 再追加后缀解析不到，
# 恒返回 0（实测窗口存在却找不到）。EnumWindows + PID/类名匹配是已验证可靠的路径。
$found = $false
$target = $p.Id
for ($i = 0; $i -lt 75; $i++) {
  $classes = New-Object System.Collections.Generic.List[string]
  $cb = [W+EnumProc]{
    param($h, $l)
    $sb = New-Object System.Text.StringBuilder 256
    [void][W]::GetClassNameW($h, $sb, 256)
    $procId = [uint32]0
    [void][W]::GetWindowThreadProcessId($h, [ref]$procId)
    if ($procId -eq $target) { $classes.Add($sb.ToString()) }
    return $true
  }
  [void][W]::EnumWindows($cb, [IntPtr]::Zero)
  if ($classes -contains "DemoAppUninstallerWnd") { $found = $true; break }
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
