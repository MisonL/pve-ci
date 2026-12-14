# pve-ci 模板构建 Step 6：sysprep 前置（构建机专用，SYSTEM via QGA）
# 前置：C:\ci 已放好 ci-unattend.xml / SetupComplete.cmd / watchdog.ps1（由 runbook 复制并 SHA 对账），
#       且安装答案 CD 与 virtio-win CD 已从 VM 配置卸下（qm set --delete）
# 行为：幂等判定 → 未 generalize 才清 Panther → 凭据自查 → BitLocker 硬闸 → sysprep /generalize（看门狗+Appx 重试）
# 判据：Sysprep_succeeded.tag 生成且 setupact 记录 tag 创建，且无致命失败行；幂等——已 generalize 的机器直接通过。
$ErrorActionPreference = "SilentlyContinue"
$out = [ordered]@{}

$need = "ci-unattend.xml","SetupComplete.cmd","watchdog.ps1"
$missing = @()
foreach ($f in $need) { if (-not (Test-Path "C:\ci\$f")) { $missing += $f } }
if ($missing.Count -gt 0) {
  $out["error"] = "missing provision files: " + ($missing -join ",")
  $out | ConvertTo-Json | Set-Content C:\ci\pre-sysprep.json -Encoding UTF8
  exit 1
}
$out["ci_files_sha256"] = (@($need | ForEach-Object { "$($_)=$((Get-FileHash "C:\ci\$_" -Algorithm SHA256).Hash.ToLower())" }) -join ";")

# --- SetupComplete 归位：Windows 只在 %WINDIR%\Setup\Scripts\SetupComplete.cmd 执行它（C:\ci 下的副本不会被运行） ---
$scDir = Join-Path $env:SystemRoot "Setup\Scripts"
New-Item -ItemType Directory -Path $scDir -Force | Out-Null
Copy-Item "C:\ci\SetupComplete.cmd" (Join-Path $scDir "SetupComplete.cmd") -Force
$out["setupcomplete_staged"] = Test-Path (Join-Path $scDir "SetupComplete.cmd")
$out["setupcomplete_staged_sha256"] = $(if (Test-Path (Join-Path $scDir "SetupComplete.cmd")) { (Get-FileHash (Join-Path $scDir "SetupComplete.cmd") -Algorithm SHA256).Hash.ToLower() } else { "MISSING" })

# --- 路径与判据（幂等判定必须在清 Panther 之前，否则会删掉判定依据的 setupact） ---
$sp = "$env:SystemRoot\System32\Sysprep\sysprep.exe"
$panther = "$env:SystemRoot\System32\Sysprep\Panther"
$tagFile = "$env:SystemRoot\System32\Sysprep\Sysprep_succeeded.tag"
$actFile = Join-Path $panther "setupact.log"
$errFile = Join-Path $panther "setuperr.log"

function Test-SysprepDone {
  if (-not (Test-Path $tagFile)) { return $false }
  if (-not (Test-Path $actFile)) { return $false }
  $hit = @(Select-String -Path $actFile -Pattern "Successfully created tag file" -SimpleMatch -ErrorAction SilentlyContinue).Count
  if ($hit -lt 1) { return $false }
  $bad = @(Select-String -Path $actFile -Pattern "Hit failure","Failed while validating Sysprep session actions","halting sysprep execution" -SimpleMatch -ErrorAction SilentlyContinue).Count
  return ($bad -eq 0)
}

function Clear-Panther {
  if (Test-Path $panther) { Remove-Item "$panther\*" -Recurse -Force -ErrorAction SilentlyContinue }
}

$alreadyDone = Test-SysprepDone
if (-not $alreadyDone) { Clear-Panther }
$out["sysprep_already_generalized"] = $alreadyDone
$out["panther_clean"] = -not [bool](Get-ChildItem $panther -ErrorAction SilentlyContinue)

# --- 凭据自查 ---
$w = Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon"
$spp = Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\SoftwareProtectionPlatform" -ErrorAction SilentlyContinue
$check = [ordered]@{
  autologon = "$($w.AutoAdminLogon)"
  defaultpassword_set = [bool]$w.DefaultPassword
  defaultuser_set = "$($w.DefaultUserName)"
  enabled_accounts = ((Get-LocalUser | Where-Object {$_.Enabled} | ForEach-Object { $_.Name }) -join ",")
  rdp_deny = (Get-ItemProperty "HKLM:\SYSTEM\CurrentControlSet\Control\Terminal Server").fDenyTSConnections
  unattend_residue = @(Get-ChildItem "C:\Windows\Panther" -Filter "Unattend.xml" -Recurse -ErrorAction SilentlyContinue).Count
  kms_configured = [bool]$spp.KeyManagementServiceName
  skiprearm = $spp.SkipRearm
}
# verify 的 cred-selfcheck 检查项读取本文件的 "ok": true；判据取凭据面（不看 Panther 的 unattend 残留，
# 那是 sysprep 为 specialize 正常放置的）
$check["ok"] = (-not $check.autologon) -and (-not $check.defaultpassword_set) -and (-not $check.defaultuser_set) -and (-not $check.enabled_accounts) -and ($check.rdp_deny -eq 1) -and (-not $check.kms_configured)
$check | ConvertTo-Json -Depth 3 | Set-Content C:\ci\cred-selfcheck.json -Encoding UTF8
$out["cred_selfcheck"] = $check

# --- BitLocker 必须完全解密（否则 sysprep 报 0x80310039 并弹窗挂起） ---
# 用 Get-BitLockerVolume 的枚举值判定，避免依赖本地化文本
$bl = Get-BitLockerVolume -MountPoint "C:" -ErrorAction SilentlyContinue
$bde = (& manage-bde -status C: 2>&1 | Out-String)
$out["bitlocker_status"] = ($bde -replace "`r`n", " ").Trim()
$blOk = $false
if ($bl) {
  $out["bitlocker_volume_status"] = "$($bl.VolumeStatus)"
  $out["bitlocker_protection"] = "$($bl.ProtectionStatus)"
  $out["bitlocker_pct"] = $bl.EncryptionPercentage
  $blOk = ("$($bl.VolumeStatus)" -eq "FullyDecrypted")
} else {
  $blOk = ($bde -match "Fully Decrypted")
}
$out["bitlocker_ok"] = $blOk
if (-not $blOk) {
  $out["error"] = "bitlocker not fully decrypted; run: manage-bde -off C: and wait"
  $out | ConvertTo-Json -Depth 5 | Set-Content C:\ci\pre-sysprep.json -Encoding UTF8
  Write-Output ($out | ConvertTo-Json -Depth 5 -Compress)
  exit 2
}

# --- sysprep /generalize（看门狗 + Appx 定向清理重试） ---
# 经验：预校验失败会弹不可见对话框并挂起；常见失败点是“包只装给某用户、未 provisioned”
# （如 MSTeams，0x80073cf2）。按 setuperr.log 点名的包定向清理后重试，最多 3 次。
$attempts = 0
$killed = $false
$spExit = $null
$ok = $alreadyDone
$badPkgs = @()
if (-not $ok) {
  while ($attempts -lt 3 -and -not $ok) {
    $attempts++
    Clear-Panther
    if (Test-Path $tagFile) { Remove-Item $tagFile -Force -ErrorAction SilentlyContinue }
    $proc = Start-Process -FilePath $sp -ArgumentList @('/generalize','/oobe','/quit','/unattend:C:\ci\ci-unattend.xml') -PassThru
    $deadline = (Get-Date).AddMinutes(15)
    while (-not $proc.HasExited -and (Get-Date) -lt $deadline) { Start-Sleep -Seconds 5 }
    if (-not $proc.HasExited) {
      $killed = $true
      Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue
    } else {
      $spExit = $proc.ExitCode
      $killed = $false
    }
    # 等日志落盘（sysprep 退出与日志收尾存在短暂时序差）
    for ($i = 0; $i -lt 6; $i++) {
      if (Test-Path $actFile) { Start-Sleep -Seconds 2; break }
      Start-Sleep -Seconds 5
    }
    $ok = Test-SysprepDone
    if ($ok) { break }
    $errText = if (Test-Path $errFile) { Get-Content $errFile -Raw } else { "" }
    $badPkgs = @([regex]::Matches($errText, 'Package (\S+) was installed for a user') | ForEach-Object { $_.Groups[1].Value } | Select-Object -Unique)
    if ($badPkgs.Count -eq 0) { break }
    foreach ($name in $badPkgs) {
      Get-AppxPackage -AllUsers $name | Remove-AppxPackage -AllUsers -ErrorAction SilentlyContinue
      $display = $name.Split('_')[0]
      Get-AppxProvisionedPackage -Online | Where-Object { $_.DisplayName -eq $display } | Remove-AppxProvisionedPackage -Online -ErrorAction SilentlyContinue
    }
  }
}

$out["sysprep_attempts"] = $attempts
$out["sysprep_killed"] = $killed
$out["sysprep_exit"] = $spExit
$out["appx_removed"] = ($badPkgs -join ";")
$out["tag_exists"] = Test-Path $tagFile
$out["generalization_state"] = (Get-ItemProperty "HKLM:\SYSTEM\Setup\Status\SysprepStatus" -ErrorAction SilentlyContinue).GeneralizationState
$out["rearm_count"] = (Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\SoftwareProtectionPlatform" -ErrorAction SilentlyContinue).SkipRearm

# --- 结果日志（setuperr 中已知良性项不计失败：EFI BCD 导出 c000000d；WaaSMedic 0x80070422=WU 按设计禁用） ---
$out["setuperr_exists"] = Test-Path $errFile
$out["setuperr"] = $(if (Test-Path $errFile) { ((Get-Content $errFile -Raw) -replace "`r`n", " | ").Trim() } else { "ABSENT" })
$out["setuperr_unexplained"] = $(if (Test-Path $errFile) {
  @(Get-Content $errFile | Where-Object { $_ -match "Error" -and $_ -notmatch "BCD:" -and $_ -notmatch "WaaSMedic" }).Count
} else { 0 })
if (Test-Path $actFile) {
  $act = Get-Content $actFile
  $out["setupact_error_lines"] = @($act | Select-String -Pattern "\[Error\]" -SimpleMatch).Count
  $out["setupact_tail"] = (@($act | Select-Object -Last 5) -join " | ")
} else {
  $out["setupact_error_lines"] = -1
}
$out["setupact_success"] = $(if (Test-Path $actFile) { @(Select-String -Path $actFile -Pattern "Successfully created tag file" -SimpleMatch -ErrorAction SilentlyContinue).Count -gt 0 } else { $false })

# 最终判据：tag + tag 创建记录 + 无致命失败行；良性 setuperr 不影响结论
$out["ok"] = [bool](Test-SysprepDone)
$out | ConvertTo-Json -Depth 5 | Set-Content C:\ci\pre-sysprep.json -Encoding UTF8
Write-Output ($out | ConvertTo-Json -Depth 5 -Compress)
if (-not $out["ok"]) { exit 3 }
exit 0
