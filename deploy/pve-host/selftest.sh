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

MIRROR_ROOT=${PVE_CI_MIRROR_ROOT:-/mnt/pve/ci-mirror}
# 每轮用唯一名字：固定名会 rm -f 掉别人的同名镜像日志/ISO（评审第 4 轮）。
STAMP=$(date -u +%Y%m%dT%H%M%S)-$$
MIRROR_NAME="ci-log-selftest-$STAMP.jsonl"
MIRROR="$MIRROR_ROOT/$MIRROR_NAME"
if [ -e "$MIRROR" ]; then echo "selftest: $MIRROR already exists, refusing"; exit 1; fi
ok "$(run mirror-put "$MIRROR 5"$'\n'hello)" "mirror-put"
if [ "$(out mirror-get "$MIRROR
")" = "hello" ]; then pass=$((pass + 1)); else echo "FAIL: mirror-get round trip"; fail=$((fail + 1)); fi
rm -f "$MIRROR"

# Large framed upload with a slow writer: dd must use fullblock, otherwise a
# short pipe read ends the copy early (seen at the 64 KiB pipe boundary).
BIG_NAME="ci-log-probe-selftest-$STAMP.jsonl"
BIG=$MIRROR_ROOT/$BIG_NAME
if [ -e "$BIG" ]; then echo "selftest: $BIG already exists, refusing"; exit 1; fi
BIGIN=$(mktemp "${TMPDIR:-/tmp}/pve-ci-selftest-big.XXXXXX") || { echo "selftest: mktemp failed"; exit 1; }
head -c 100000 /dev/urandom > "$BIGIN"
PVE_CI_MIRROR_ROOT="$MIRROR_ROOT" PVE_CI_PROBE_NAME="$BIG_NAME" python3 - "$BIGIN" <<'PY' | SSH_ORIGINAL_COMMAND=mirror-put "$HOST" >/dev/null 2>&1
import os, sys, time
data = open(sys.argv[1], "rb").read()
root = os.environ["PVE_CI_MIRROR_ROOT"].rstrip("/")
name = os.environ["PVE_CI_PROBE_NAME"]
os.write(1, f"{root}/{name} {len(data)}\n".encode())
for i in range(0, len(data), 4096):
    os.write(1, data[i:i + 4096])
    time.sleep(0.005)
PY
if [ "$(stat -c %s "$BIG" 2>/dev/null)" = "100000" ] && cmp -s "$BIGIN" "$BIG"; then
	pass=$((pass + 1))
else
	echo "FAIL: mirror-put 100000-byte slow write"; fail=$((fail + 1))
fi
ok "$(run mirror-probe-delete "$BIG
")" "mirror-probe-delete"
rm -f "$BIGIN"

ISO_NAME="ci-selftest-$STAMP.iso"
ISO_DIR=$MIRROR_ROOT/template/iso
ISO=$ISO_DIR/$ISO_NAME
mkdir -p "$ISO_DIR"
if [ -e "$ISO" ]; then echo "selftest: $ISO already exists, refusing"; exit 1; fi
ok "$(run iso-path "hdd:iso/ci-selftest-missing-$STAMP.iso"$'\n')" "iso-path before upload"
ok "$(run iso-alloc "hdd:iso/$ISO_NAME"$'\n100000\n')" "iso-alloc"
if [ "$(stat -c %s "$ISO" 2>/dev/null)" = "100000" ]; then pass=$((pass + 1)); else echo "FAIL: iso-alloc size"; fail=$((fail + 1)); fi
bad "$(run iso-alloc "hdd:iso/$ISO_NAME"$'\n100000\n')" "iso-alloc existing"
ok "$(run iso-put "hdd:iso/$ISO_NAME 5"$'\nhello')" "iso-put"
ok "$(run iso-path "hdd:iso/$ISO_NAME"$'\n')" "iso-path"
ok "$(run iso-delete "$ISO
")" "iso-delete"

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
bad "$(run iso-put "hdd:iso/ci-selftest2-$STAMP.iso 10"$'\nhi')" "iso-put size mismatch"
echo "selftest: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
