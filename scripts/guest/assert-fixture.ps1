# pve-ci guest: 夹具断言（服务 Running/StartPending、C:\DemoTest exe、CP 键双视图）
# exit 0=通过 / 1=失败
$ErrorActionPreference = "Stop"
$svc = Get-Service -Name "DemoLoginSelfTest" -ErrorAction SilentlyContinue
if (-not $svc) { exit 1 }
if ($svc.Status -notin "Running","StartPending") { exit 1 }
if (-not (Test-Path "C:\DemoTest\DemoLoginSelfTest.exe")) { exit 1 }
$view64 = Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Authentication\Credential Providers\{5FA1F1E3-7B3E-4C0D-9A2B-000000000001}" -ErrorAction SilentlyContinue
$view32 = Get-ItemProperty "HKLM:\SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Authentication\Credential Providers\{5FA1F1E3-7B3E-4C0D-9A2B-000000000001}" -ErrorAction SilentlyContinue
if (-not $view64 -or -not $view32) { exit 1 }
exit 0
