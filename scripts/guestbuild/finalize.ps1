# pve-ci 模板构建 Step 5：系统配置收口（构建机专用，SYSTEM via QGA）
# NTP 多源 → 防火墙 D2（fw.ps1）→ 关闭 WU → 凭据面断言（RDP/自动登录/启用账户白名单）
# → 删除构建期 ciadmin（克隆首启由 ci-unattend.xml 重建）→ ReTrim → C:\ci\finalize.json
$ErrorActionPreference = "SilentlyContinue"
$out = [ordered]@{}

# --- NTP 多源（办公网 UDP/123 可能被拦，失败不中断；运行期由 pre-checks 兜底） ---
$peers = "ntp.aliyun.com,0x8 time.windows.com,0x8 192.0.2.254,0x8"
$null = & w32tm /config /manualpeerlist:"$peers" /syncfromflags:manual /reliable:no /update 2>&1
$out["ntp_config_rc"] = $LASTEXITCODE
Restart-Service w32time -ErrorAction SilentlyContinue
$null = & w32tm /resync /force 2>&1
$out["ntp_resync_rc"] = $LASTEXITCODE
$out["ntp_status"] = ((& w32tm /query /status 2>&1) -join " | ")
$out["ntp_source"] = ((& w32tm /query /source 2>&1) -join " | ")

# --- 防火墙 D2 全部项 ---
& powershell -NoProfile -ExecutionPolicy Bypass -File C:\ci\fw.ps1 | Out-Null
$out["fw_json"] = $(if (Test-Path C:\ci\fw.json) { [IO.File]::ReadAllText("C:\ci\fw.json") } else { "MISSING" })

# --- 关闭 Windows Update（模板不再取补丁） ---
$null = & reg add "HKLM\SOFTWARE\Policies\Microsoft\Windows\WindowsUpdate\AU" /v NoAutoUpdate /t REG_DWORD /d 1 /f 2>&1
foreach ($svc in "wuauserv","UsoSvc","BITS","WaaSMedicSvc","DoSvc") {
  $null = & sc.exe config $svc start= disabled 2>&1
  $null = & sc.exe stop $svc 2>&1
}
$null = & reg add "HKLM\SYSTEM\CurrentControlSet\Services\UpdateOrchestrator" /v Start /t REG_DWORD /d 4 /f 2>&1
# sc.exe 对受保护服务（WaaSMedicSvc/DoSvc）可能拒绝/被还原，注册表 Start=4 兜底
foreach ($svc in "WaaSMedicSvc","DoSvc","UsoSvc") {
  $null = & reg add "HKLM\SYSTEM\CurrentControlSet\Services\$svc" /v Start /t REG_DWORD /d 4 /f 2>&1
}
$svcReg = @{}
foreach ($svc in "wuauserv","UsoSvc","BITS","WaaSMedicSvc","DoSvc") {
  $svcReg[$svc] = (Get-ItemProperty "HKLM:\SYSTEM\CurrentControlSet\Services\$svc" -ErrorAction SilentlyContinue).Start
}
$out["wu_services_start_reg"] = ($svcReg.GetEnumerator() | ForEach-Object { "$($_.Key)=$($_.Value)" }) -join ";"
$out["update_orchestrator_start"] = (Get-ItemProperty "HKLM:\SYSTEM\CurrentControlSet\Services\UpdateOrchestrator" -ErrorAction SilentlyContinue).Start

# --- 凭据面断言 ---
$w = Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon"
$out["autologon"] = "$($w.AutoAdminLogon)"
$out["defaultpwd_set"] = [bool]$w.DefaultPassword
$out["defaultuser_set"] = "$($w.DefaultUserName)"
$out["rdp_deny"] = (Get-ItemProperty "HKLM:\SYSTEM\CurrentControlSet\Control\Terminal Server").fDenyTSConnections
$out["enabled_accounts_before"] = ((Get-LocalUser | Where-Object {$_.Enabled} | ForEach-Object { $_.Name }) -join ",")

# --- 构建期账户清除：ciadmin 由克隆首启的 ci-unattend.xml 重建 ---
if (Get-LocalUser -Name ciadmin -ErrorAction SilentlyContinue) {
  Remove-LocalUser -Name ciadmin -ErrorAction SilentlyContinue
  $out["ciadmin_removed"] = -not [bool](Get-LocalUser -Name ciadmin -ErrorAction SilentlyContinue)
} else { $out["ciadmin_removed"] = "absent" }
$out["enabled_accounts_after"] = ((Get-LocalUser | Where-Object {$_.Enabled} | ForEach-Object { $_.Name }) -join ",")

# --- ReTrim ---
Optimize-Volume -DriveLetter C -ReTrim -ErrorAction SilentlyContinue | Out-Null
$out["retrim_rc"] = $LASTEXITCODE

$out | ConvertTo-Json -Depth 4 | Set-Content C:\ci\finalize.json -Encoding UTF8
Write-Output ($out | ConvertTo-Json -Depth 4 -Compress)
exit 0
