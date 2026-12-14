# pve-ci guest: 夹具断言（服务定义存在、C:\DemoTest exe、CP 键双视图）
# exit 0=通过 / 1=失败
# 不要求服务 Running：hangsvc 是死循环进程、没有服务控制分派器，SCM 必然回 1053 并置 Stopped。
# 夹具要证明的是"服务定义存在、卸载器会删除它"，运行态由后续卸载测试覆盖。
$ErrorActionPreference = "Stop"
$svc = Get-Service -Name "DemoLoginSelfTest" -ErrorAction SilentlyContinue
if (-not $svc) { exit 1 }
if (-not (Test-Path "C:\DemoTest\DemoLoginSelfTest.exe")) { exit 1 }
$view64 = Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Authentication\Credential Providers\{11111111-2222-3333-4444-555555555555}" -ErrorAction SilentlyContinue
$view32 = Get-ItemProperty "HKLM:\SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Authentication\Credential Providers\{11111111-2222-3333-4444-555555555555}" -ErrorAction SilentlyContinue
if (-not $view64 -or -not $view32) { exit 1 }
exit 0
