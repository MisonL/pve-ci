# pve-ci guest: staging ISO 校验与落位
# 退出码：0 成功 / 2 无光驱 / 3 缺 manifest / 4 缺文件 / 5 哈希不符
param([string]$Nonce = "")
$ErrorActionPreference = "Stop"
$cd = Get-CimInstance Win32_LogicalDisk -Filter "DriveType=5" |
  Where-Object { Test-Path -LiteralPath (Join-Path $_.DeviceID "manifest.sha256") } |
  Select-Object -First 1
if (-not $cd) { exit 2 }
$root = $cd.DeviceID + "\"
$manifestPath = Join-Path $root "manifest.sha256"
if (-not (Test-Path -LiteralPath $manifestPath)) { exit 3 }
$hashes = [ordered]@{}
# manifest 由控制器按 UTF-8 无 BOM 写入；显式指定编码，别依赖 PS 5.1 的 ANSI 默认。
foreach ($line in Get-Content -LiteralPath $manifestPath -Encoding UTF8) {
  if (-not $line.Trim()) { continue }
  $parts = $line -split "  "
  if ($parts.Count -ne 2) { exit 3 }
  $expected = $parts[0].ToLower()
  $rel = $parts[1].TrimStart("/")
  $src = Join-Path $root ($rel -replace "/", "\")
  if (-not (Test-Path -LiteralPath $src)) { exit 4 }
  $actual = (Get-FileHash -Algorithm SHA256 -LiteralPath $src).Hash.ToLower()
  if ($actual -ne $expected) { exit 5 }
  $hashes[$rel] = $actual
}
New-Item -ItemType Directory -Force -Path "C:\ci" | Out-Null
foreach ($rel in $hashes.Keys) {
  $src = Join-Path $root ($rel -replace "/", "\")
  $dest = $null
  if ($rel -like "layout/ci/*") { $dest = "C:\ci\" + $rel.Substring("layout/ci/".Length) }
  elseif ($rel -like "layout/C_/*") { $dest = "C:\" + $rel.Substring("layout/C_/".Length) }
  elseif ($rel -like "guest/*") { $dest = "C:\ci\" + $rel.Substring("guest/".Length) }
  if ($dest) { Copy-Item -Force -LiteralPath $src -Destination $dest }
}
$out = @{ nonce = $Nonce; machineGuid = (Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Cryptography").MachineGuid; files = $hashes } |
  ConvertTo-Json -Depth 4
$tmp = "C:\ci\hashes.json.tmp"
Set-Content -LiteralPath $tmp -Value $out -Encoding UTF8
Move-Item -Force -LiteralPath $tmp -Destination "C:\ci\hashes.json"
exit 0
