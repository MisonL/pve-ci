# pve-ci guest: SLS 端点 TCP 探针（3s），结果写证据文件；不参与通过判定
param([string]$Endpoint = "", [int]$Port = 443)
$result = @{ endpoint = $Endpoint; port = $Port; ok = $false; error = $null; at = (Get-Date).ToUniversalTime().ToString("o") }
try {
  $c = New-Object Net.Sockets.TcpClient
  $t = $c.BeginConnect($Endpoint, $Port, $null, $null)
  if (-not $t.AsyncWaitHandle.WaitOne(3000)) { throw "connect timeout" }
  $c.EndConnect($t)
  $c.Close()
  $result.ok = $true
} catch { $result.error = $_.Exception.Message }
New-Item -ItemType Directory -Force -Path "C:\ci\evidence" | Out-Null
Set-Content "C:\ci\evidence\sls-probe.json" ($result | ConvertTo-Json) -Encoding UTF8
exit 0
