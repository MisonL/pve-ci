#!/bin/bash
# Run on the PVE host as root after installing the wrapper:
#   deploy/pve-host/selftest.sh [vmid]
# Exercises the wrapper through SSH_ORIGINAL_COMMAND + stdin, with a throwaway
# VMID in 900-999. Positive cases must exit 0; negative cases must exit 65/66.
set -u
VMID=${1:-950}
HOST=/usr/local/sbin/pve-ci-host
pass=0
fail=0

ok() { if [ "$1" -eq 0 ]; then pass=$((pass + 1)); else echo "FAIL(expect 0): $2"; fail=$((fail + 1)); fi; }
bad() { if [ "$1" -eq 65 ] || [ "$1" -eq 66 ]; then pass=$((pass + 1)); else echo "FAIL(expect 65/66): $2 -> $1"; fail=$((fail + 1)); fi; }

run() { local verb=$1 input=$2; SSH_ORIGINAL_COMMAND=$verb "$HOST" <<<"$input" >/dev/null 2>&1; echo $?; }

ok "$(run qm-list '')" "qm-list"
ok "$(run qm-config '899')" "qm-config 899"
bad "$(run qm-config '100')" "qm-config 100"
bad "$(run qm-clone $'899\nci-x\nd')" "clone onto template vmid"
bad "$(run qm-destroy '899\n0')" "destroy template vmid"
bad "$(run qm-status $'950\n950')" "extra input line"
bad "$(run 'qm;rm' '')" "compound verb"
bad "$(run qm-set-tags $'950\na b')" "tags with space"
bad "$(run sha256 '/etc/shadow')" "sha256 outside mirror root"
bad "$(run exposure-probe '8.8.8.8')" "exposure probe outside CI net"
bad "$(run qm-guest-exec $'950\n0\n0\n2\na\nb\nc')" "guest exec extra argv"
echo "selftest: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
