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
  # 克隆首启 OOBE 期间 Windows 会短暂把 AutoAdminLogon 置 1（用于创建用户画像，随后自动清除）。
  # 真正要拦的是"能凭存储口令自动登录"：AutoAdminLogon=1 且 DefaultPassword 存在。
  if ($w.AutoAdminLogon -eq "1" -and $w.DefaultPassword) { Fail "autologon" "AutoAdminLogon=1 with DefaultPassword set" } else { Pass "autologon" }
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
# 正向对照探针：宿主 exposure-probe 会 ping 本机 IP，证明宿主→测试网的 forward 路径真的通
# （forward 白名单失配时三次端口探测会全超时、输出为空，被误当成「端口全关」）。只放行
# ICMPv4 echo-request；其余入站仍按默认 Block。
try {
  if (-not (Get-NetFirewallRule -DisplayName "pve-ci-icmp-echo" -ErrorAction SilentlyContinue)) {
    New-NetFirewallRule -DisplayName "pve-ci-icmp-echo" -Direction Inbound -Protocol ICMPv4 -IcmpType 8 -Action Allow -Profile Any -ErrorAction Stop | Out-Null
  }
  Pass "fw-icmp-probe"
} catch { Fail "fw-icmp-probe" "cannot allow ICMPv4 echo for host exposure probe" }
# 445 在 guest 内探测：LanmanServer 停用后本机也连不上，属服务级断言。
# 135/3389 的“网络侧无入口”不能在 guest 内证明（本机/自身 IP 连接不走防火墙），
# 由 controller 侧 TCP 探测 445/135/3389 完成；这里只记录 IP 供其使用。
$c = New-Object Net.Sockets.TcpClient
try { $c.Connect("127.0.0.1", 445); $c.Close(); Fail "probe-445" "port reachable" }
catch { Pass "probe-445" }
if ((Get-MpComputerStatus).RealTimeProtectionEnabled) { Pass "av-realtime" } else { Fail "av-realtime" "real-time protection off" }
if ($ControllerUnix -gt 0) {
  $skew = [math]::Abs([DateTimeOffset]::UtcNow.ToUnixTimeSeconds() - $ControllerUnix)
  if ($skew -le 120) { Pass "clock-skew" } else { Fail "clock-skew" "$skew s" }
}
# 网络 ready 三态（仅证据性判定：非 169.254 且网关可达）
try {
  $ip = (Get-NetIPAddress -AddressFamily IPv4 | Where-Object { $_.IPAddress -notlike "127.*" -and $_.IPAddress -notlike "169.254.*" } | Select-Object -First 1).IPAddress
  $result.ip = $ip
  $gw = (Get-NetRoute -DestinationPrefix "0.0.0.0/0" | Select-Object -First 1).NextHop
  if ($ip -and $gw -and (Test-Connection -ComputerName $gw -Count 1 -Quiet)) { Pass "network-ready" } else { Fail "network-ready" "ip=$ip gw=$gw" }
} catch { Fail "network-ready" $_.Exception.Message }

$out = $result | ConvertTo-Json -Depth 5
Set-Content -Path "C:\ci\evidence\prechecks.json" -Value $out -Encoding UTF8
if (-not $result.ok) { exit 1 }
exit 0
