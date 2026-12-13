# pve-ci guest: 运行期前置断言（fail-closed）
# 退出码：0 全部通过 / 1 任一失败；结果写 C:\ci\evidence\prechecks.json
param([string]$Nonce = "", [long]$ControllerUnix = 0)
$ErrorActionPreference = "Stop"
New-Item -ItemType Directory -Force -Path "C:\ci\logs", "C:\ci\evidence" | Out-Null
$result = [ordered]@{
  ok = $true; nonce = $Nonce
  machineGuid = (Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Cryptography").MachineGuid
  boot = (Get-CimInstance Win32_OperatingSystem).LastBootUpTime.ToUniversalTime().ToString("o")
  checks = [ordered]@{}
}
function Fail([string]$id, [string]$why) { $result.ok = $false; $result.checks[$id] = "FAIL: $why" }
function Pass([string]$id) { $result.checks[$id] = "ok" }

$pfro = (Get-ItemProperty "HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager" -Name PendingFileRenameOperations -ErrorAction SilentlyContinue).PendingFileRenameOperations
if ($pfro) { Fail "pfro" "PendingFileRenameOperations not empty" } else { Pass "pfro" }
if (Test-Path "HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon") {
  $w = Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon"
  if ($w.AutoAdminLogon -eq "1") { Fail "autologon" "AutoAdminLogon=1" } else { Pass "autologon" }
  if ($w.DefaultPassword) { Fail "defaultpass" "DefaultPassword present" } else { Pass "defaultpass" }
}
$rdp = (Get-ItemProperty "HKLM:\SYSTEM\CurrentControlSet\Control\Terminal Server" -Name fDenyTSConnections -ErrorAction SilentlyContinue).fDenyTSConnections
if ($rdp -eq 1) { Pass "rdp-off" } else { Fail "rdp-off" "fDenyTSConnections=$rdp" }
$interactive = @(Get-ScheduledTask | Where-Object { $_.Settings -and $_.State -ne "Disabled" -and (Get-ScheduledTaskInfo $_.TaskName -ErrorAction SilentlyContinue) -and $_.Principal.LogonType -eq "Interactive" })
if ($interactive.Count -eq 0) { Pass "no-interactive-tasks" } else { Fail "no-interactive-tasks" "$($interactive.Count) interactive tasks" }

# 防火墙三 profile 断言 + Public 归位（重试 30s，失败 fail-closed）
$rehomed = $false
for ($i = 0; $i -lt 15; $i++) {
  try {
    $current = Get-NetConnectionProfile -ErrorAction Stop
    if ($current.NetworkCategory -ne "Public") {
      Set-NetConnectionProfile -InterfaceAlias $current.InterfaceAlias -NetworkCategory Public -ErrorAction Stop
    }
    $rehomed = $true; break
  } catch { Start-Sleep -Seconds 2 }
}
if ($rehomed) { Pass "public-rehome" } else { Fail "public-rehome" "cannot re-home network to Public" }
foreach ($p in "Domain", "Private", "Public") {
  $fw = Get-NetFirewallProfile -Profile $p
  if ($fw.Enabled -and $fw.DefaultInboundAction -eq "Block") { Pass "fw-$p" } else { Fail "fw-$p" "enabled=$($fw.Enabled) inbound=$($fw.DefaultInboundAction)" }
}
# 445/135 负向探针（本机连本机失败=已拦）
foreach ($port in 445, 135) {
  $c = New-Object Net.Sockets.TcpClient
  try { $c.Connect("127.0.0.1", $port); $c.Close(); Fail "probe-$port" "port reachable" }
  catch { Pass "probe-$port" }
}
if ((Get-MpComputerStatus).RealTimeProtectionEnabled) { Pass "av-realtime" } else { Fail "av-realtime" "real-time protection off" }
if ($ControllerUnix -gt 0) {
  $skew = [math]::Abs([DateTimeOffset]::UtcNow.ToUnixTimeSeconds() - $ControllerUnix)
  if ($skew -le 120) { Pass "clock-skew" } else { Fail "clock-skew" "$skew s" }
}
# 网络 ready 三态（仅证据性判定：非 169.254 且网关可达）
try {
  $ip = (Get-NetIPAddress -AddressFamily IPv4 | Where-Object { $_.IPAddress -notlike "127.*" -and $_.IPAddress -notlike "169.254.*" } | Select-Object -First 1).IPAddress
  $gw = (Get-NetRoute -DestinationPrefix "0.0.0.0/0" | Select-Object -First 1).NextHop
  if ($ip -and $gw -and (Test-Connection -ComputerName $gw -Count 1 -Quiet)) { Pass "network-ready" } else { Fail "network-ready" "ip=$ip gw=$gw" }
} catch { Fail "network-ready" $_.Exception.Message }

$out = $result | ConvertTo-Json -Depth 5
Set-Content -Path "C:\ci\evidence\prechecks.json" -Value $out -Encoding UTF8
if (-not $result.ok) { exit 1 }
exit 0
