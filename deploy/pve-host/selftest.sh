#!/bin/bash
# Run on the PVE host as root after installing the wrapper:
#   deploy/pve-host/selftest.sh [vmid]
# Exercises the wrapper through SSH_ORIGINAL_COMMAND + stdin. Positive cases
# must exit 0; negative cases must exit 65/66. Uses only validation paths and
# throwaway ci-* mirror/ISO files; never touches real VMs.
set -u
VMID=${1:-950}
NODE=$(hostname -s)
HOST=/usr/local/sbin/pve-ci-host
pass=0
fail=0

ok() { if [ "$1" -eq 0 ]; then pass=$((pass + 1)); else echo "FAIL(expect 0): $2"; fail=$((fail + 1)); fi; }
bad() { if [ "$1" -eq 65 ] || [ "$1" -eq 66 ]; then pass=$((pass + 1)); else echo "FAIL(expect 65/66): $2 -> $1"; fail=$((fail + 1)); fi; }

run() { local verb=$1 input=$2; printf '%s' "$input" | SSH_ORIGINAL_COMMAND=$verb "$HOST" >/dev/null 2>&1; echo $?; }
out() { local verb=$1 input=$2; printf '%s' "$input" | SSH_ORIGINAL_COMMAND=$verb "$HOST" 2>/dev/null; }

ok "$(run qm-list '')" "qm-list"
ok "$(run qm-config $'899\n')" "qm-config 899"
ok "$(run qm-status $'899\n')" "qm-status 899"
ok "$(run pvesh-get $'/nodes/'"$NODE"$'/status\n')" "pvesh-get node status"
ok "$(run pvesm-list $'hdd\n')" "pvesm-list hdd"
ok "$(run pvesm-path $'hdd:iso/ci-selftest.iso\n')" "pvesm-path"
ok "$(run lvs '')" "lvs"
ok "$(run vgs '')" "vgs"
ok "$(run thin-water '')" "thin-water"

MIRROR=/mnt/pve-data/ci-log-selftest.jsonl
rm -f "$MIRROR"
ok "$(run mirror-put $'/mnt/pve-data/ci-log-selftest.jsonl 5\nhello')" "mirror-put"
if [ "$(out mirror-get $'/mnt/pve-data/ci-log-selftest.jsonl\n')" = "hello" ]; then pass=$((pass + 1)); else echo "FAIL: mirror-get round trip"; fail=$((fail + 1)); fi
rm -f "$MIRROR"

# Large framed upload with a slow writer: dd must use fullblock, otherwise a
# short pipe read ends the copy early (seen at the 64 KiB pipe boundary).
BIG=/mnt/pve-data/ci-log-probe-selftest.jsonl
BIGIN=/tmp/pve-ci-selftest-big.bin
rm -f "$BIG" "$BIGIN"
head -c 100000 /dev/urandom > "$BIGIN"
python3 - "$BIGIN" <<'PY' | SSH_ORIGINAL_COMMAND=mirror-put "$HOST" >/dev/null 2>&1
import os, sys, time
data = open(sys.argv[1], "rb").read()
os.write(1, f"/mnt/pve-data/ci-log-probe-selftest.jsonl {len(data)}\n".encode())
for i in range(0, len(data), 4096):
    os.write(1, data[i:i + 4096])
    time.sleep(0.005)
PY
if [ "$(stat -c %s "$BIG" 2>/dev/null)" = "100000" ] && cmp -s "$BIGIN" "$BIG"; then
	pass=$((pass + 1))
else
	echo "FAIL: mirror-put 100000-byte slow write"; fail=$((fail + 1))
fi
ok "$(run mirror-probe-delete $'/mnt/pve-data/ci-log-probe-selftest.jsonl\n')" "mirror-probe-delete"
rm -f "$BIGIN"

ISO=/mnt/pve-data/template/iso/ci-selftest.iso
rm -f "$ISO"
ok "$(run iso-path $'hdd:iso/ci-selftest-missing.iso\n')" "iso-path before upload"
ok "$(run iso-alloc $'hdd:iso/ci-selftest.iso\n100000\n')" "iso-alloc"
if [ "$(stat -c %s "$ISO" 2>/dev/null)" = "100000" ]; then pass=$((pass + 1)); else echo "FAIL: iso-alloc size"; fail=$((fail + 1)); fi
bad "$(run iso-alloc $'hdd:iso/ci-selftest.iso\n100000\n')" "iso-alloc existing"
ok "$(run iso-put $'hdd:iso/ci-selftest.iso 5\nhello')" "iso-put"
ok "$(run iso-path $'hdd:iso/ci-selftest.iso\n')" "iso-path"
ok "$(run iso-delete $'/mnt/pve-data/template/iso/ci-selftest.iso\n')" "iso-delete"
rm -f "$ISO"

bad "$(run qm-config $'100\n')" "qm-config 100"
bad "$(run qm-status $'899\nextra\n')" "extra input line"
bad "$(run qm-clone $'899\nci-x\nd\n')" "clone onto template vmid"
bad "$(run qm-clone $'950\nBAD\nd\n')" "bad clone name"
bad "$(run qm-destroy $'899\n0\n')" "destroy template vmid"
bad "$(run qm-set-tags $'899\ntag\n')" "set tags on template"
bad "$(run 'qm;rm' '')" "compound verb"
bad "$(run qm-set-tags $'950\na b\n')" "tags with space"
bad "$(run qm-set-scsi-iso $'950\nhdd:iso/evil.iso\n')" "bad iso volid"
bad "$(run iso-delete $'100:iso/x\n')" "iso-delete outside"
bad "$(run sha256 $'/etc/shadow\n')" "sha256 outside mirror root"
bad "$(run exposure-probe $'8.8.8.8\n')" "exposure probe outside CI net"
bad "$(run qm-guest-exec $'950\n0\n0\n2\na\nb\nc\n')" "guest exec extra argv"
bad "$(run qm-guest-exec $'950\n0\n0\n65\nx\n')" "guest exec argc over 64"
bad "$(run qm-guest-exec $'950\n0\n0\n1\na;b\n')" "guest exec bad arg"
bad "$(run qm-guest-exec-status $'950\nabc\n')" "bad pid"
bad "$(run pvesh-get $'/nodes/'"$NODE"$'/status\nextra\n')" "pvesh extra line"
bad "$(run iso-put $'hdd:iso/ci-selftest2.iso 10\nhi')" "iso-put size mismatch"
echo "selftest: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
