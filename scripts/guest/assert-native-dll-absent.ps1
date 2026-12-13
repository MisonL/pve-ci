# pve-ci guest: x86 卸载后 System32 原生 DLL 必须缺席
if (Test-Path "C:\Windows\System32\DemoLoginSelfTestProvider.dll") { exit 1 }
exit 0
