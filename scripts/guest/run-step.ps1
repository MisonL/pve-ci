# pve-ci guest: 单步执行器。日志首行写见证；ps1 走 -EncodedCommand（UTF-16LE base64）；
# cmd 只允许固定 argv 白名单（不经 shell 二次解析）；退出码取 Process.ExitCode。
# 用法：run-step.ps1 -Id <id> -Shell cmd|ps1 -CommandB64 <b64> -LogDir <dir> -Nonce <nonce> [-AppLog <path>]
param([Parameter(Mandatory=$true)][string]$Id, [Parameter(Mandatory=$true)][ValidateSet("cmd","ps1")][string]$Shell,
      [Parameter(Mandatory=$true)][string]$CommandB64, [Parameter(Mandatory=$true)][string]$LogDir,
      [Parameter(Mandatory=$true)][string]$Nonce, [string]$AppLog = "")
$ErrorActionPreference = "Stop"
New-Item -ItemType Directory -Force -Path $LogDir | Out-Null
$logPath = Join-Path $LogDir ($Id + ".out.log")
$machine = (Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Cryptography").MachineGuid
$boot = (Get-CimInstance Win32_OperatingSystem).LastBootUpTime.ToUniversalTime().ToString("yyyyMMddHHmmss")
$seq = 1
if (Test-Path "C:\ci\step.seq") { $seq = [int](Get-Content "C:\ci\step.seq") + 1 }
Set-Content "C:\ci\step.seq" $seq
$witness = "$Nonce step=$Id seq=$seq machine=$machine boot=$boot"
Set-Content -Path $logPath -Value $witness -Encoding UTF8

$psi = New-Object System.Diagnostics.ProcessStartInfo
$psi.UseShellExecute = $false
$psi.RedirectStandardOutput = $true
$psi.RedirectStandardError = $true
# 被测程序（Go 编译，含 selftest/uninstaller）向管道写 UTF-8 字节；不显式指定时
# ReadToEnd 按控制台 OEM 代码页（zh-CN 936）解码，中文成了乱码、断言全部落空（实测）。
try {
  $utf8 = New-Object System.Text.UTF8Encoding($false)
  $psi.StandardOutputEncoding = $utf8
  $psi.StandardErrorEncoding = $utf8
} catch { }
$cmdLine = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($CommandB64))
if ($Shell -eq "ps1") {
  $psi.FileName = "$env:SystemRoot\System32\WindowsPowerShell\v1.0\powershell.exe"
  $psi.Arguments = '-NoProfile -ExecutionPolicy Bypass -File ' + $cmdLine
} else {
  $psi.FileName = "$env:SystemRoot\System32\cmd.exe"
  $psi.Arguments = '/d /s /c "' + $cmdLine + '"'
}
$p = [System.Diagnostics.Process]::Start($psi)
# 两个管道必须并发读：先 ReadToEnd stdout 再读 stderr，被测程序往 stderr 写满
# 管道缓冲（约 4-64KiB）就会把整个步骤卡死到超时。异步读完后等退出再取结果。
$outTask = $p.StandardOutput.ReadToEndAsync()
$errTask = $p.StandardError.ReadToEndAsync()
$p.WaitForExit()
$stdout = $outTask.Result
$stderr = $errTask.Result
$code = $p.ExitCode
Add-Content -Path $logPath -Value $stdout -Encoding UTF8
if ($stderr) { Add-Content -Path $logPath -Value ("[stderr] " + $stderr) -Encoding UTF8 }
Add-Content -Path $logPath -Value ("RUNSTEP-END id=$Id exit=$code") -Encoding UTF8
# appLog 见证盖戳：guest 侧在步骤结束后把见证首行前置写回（controller 不伪造）
# AppLog 来自 ci.json（controller 已按 guestpath 谓词校验）：用 -LiteralPath，避免通配符按别的文件解析。
if ($AppLog -and (Test-Path -LiteralPath $AppLog)) {
  $orig = [IO.File]::ReadAllBytes($AppLog)
  $witnessBytes = [Text.Encoding]::UTF8.GetBytes($witness + [Environment]::NewLine)
  [IO.File]::WriteAllBytes($AppLog, $witnessBytes + $orig)
}
exit $code
