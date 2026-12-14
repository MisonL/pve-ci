@echo off
rem pve-ci: per-clone first-boot finishing (SYSTEM, before logon). Registers watchdog + marks success.
setlocal
if not exist C:\ci mkdir C:\ci
if not exist C:\ci\logs mkdir C:\ci\logs
if not exist C:\ci\evidence mkdir C:\ci\evidence
schtasks /Create /F /TN "pve-ci-watchdog" /SC MINUTE /MO 10 /RU SYSTEM /RL HIGHEST /TR "powershell -NoProfile -ExecutionPolicy Bypass -File C:\ci\watchdog.ps1" >nul 2>&1
if errorlevel 1 (echo failed> C:\ci\setupcomplete.bad) else (echo ok> C:\ci\setupcomplete.ok)
exit /b 0
