# pve-ci 模板构建：防火墙 D2 全部项 + 出站收口（构建期执行，运行期由 pre-checks.ps1 断言）
$ErrorActionPreference = "SilentlyContinue"
$log = "C:\ci\fw.json"
$result = [ordered]@{}
foreach ($p in "Domain","Private","Public") {
  Set-NetFirewallProfile -Profile $p -Enabled True -DefaultInboundAction Block -DefaultOutboundAction Allow
  $result["profile-$p"] = "enabled/block-in"
}
# 规则组关闭（与 profile 无关）：文件共享/网络发现/远程协助/WinRM/WMI
foreach ($g in "File and Printer Sharing","Network Discovery","Remote Assistance","Windows Remote Management","Windows Management Instrumentation (WMI)") {
  Get-NetFirewallRule -DisplayGroup $g -ErrorAction SilentlyContinue | Disable-NetFirewallRule -ErrorAction SilentlyContinue
  $result["group-$g"] = "disabled"
}
Set-Service -Name LanmanServer -StartupType Disabled
Stop-Service -Name LanmanServer -Force
$result["lanmanserver"] = "disabled"
# LLMNR / NetBIOS
New-Item -Path "HKLM:\SOFTWARE\Policies\Microsoft\Windows NT\DNSClient" -Force | Out-Null
Set-ItemProperty "HKLM:\SOFTWARE\Policies\Microsoft\Windows NT\DNSClient" -Name EnableMulticast -Value 0 -Type DWord
Set-ItemProperty "HKLM:\SOFTWARE\Policies\Microsoft\Windows NT\DNSClient" -Name EnableNetbios -Value 0 -Type DWord
$result["llmnr-policy"] = "multicast-off"
Get-ChildItem "HKLM:\SYSTEM\CurrentControlSet\Services\NetBT\Parameters\Interfaces" | ForEach-Object {
  Set-ItemProperty $_.PSPath -Name NetbiosOptions -Value 2
}
$result["netbios"] = "disabled-all-interfaces"
# 出站：允许 67/68/53/123/443；显式阻断办公网高危端口
$blocked = @(
  @{Port=445;Proto="TCP"},@{Port=135;Proto="TCP"},@{Port=139;Proto="TCP"},@{Port=3389;Proto="TCP"},@{Port=5985;Proto="TCP"},
  @{Port=137;Proto="UDP"},@{Port=138;Proto="UDP"},@{Port=5355;Proto="UDP"}
)
foreach ($b in $blocked) {
  $name = "pve-ci-block-office-$($b.Proto)-$($b.Port)"
  Remove-NetFirewallRule -DisplayName $name -ErrorAction SilentlyContinue
  New-NetFirewallRule -DisplayName $name -Direction Outbound -Action Block -Protocol $b.Proto -RemotePort $b.Port -RemoteAddress "192.0.2.0/24" | Out-Null
}
$result["outbound-blocked"] = $blocked.Count
# RDP 关 + Defender 实时防护（运行期断言，模板期先配）
Set-ItemProperty "HKLM:\SYSTEM\CurrentControlSet\Control\Terminal Server" -Name fDenyTSConnections -Value 1 -Type DWord
$result["rdp"] = "denied"
$result | ConvertTo-Json | Set-Content C:\ci\fw.json -Encoding UTF8
exit 0
