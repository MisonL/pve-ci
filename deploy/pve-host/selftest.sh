#!/bin/bash
# Run on the PVE host as root after installing the wrapper:
#   deploy/pve-host/selftest.sh [vmid]
# Exercises the wrapper through SSH_ORIGINAL_COMMAND + stdin. Positive cases
# must exit 0; negative cases must exit 65/66. Uses only validation paths and
# throwaway ci-* mirror/ISO files; never touches real VMs.
set -u
NODE=$(hostname -s)
HOST=/usr/local/sbin/pve-ci-host
# 部署常量从已安装的 wrapper 里读：TEMPLATE_VMID / ISO_STORAGE / MIRROR_ROOT 都是安装时按
# 环境改的常量，selftest 再抄一份就会在换模板 id / 换 ISO 存储后测错对象（评审 P3-4）。
TEMPLATE_VMID=$(sed -n 's/^TEMPLATE_VMID=\([0-9][0-9]*\).*/\1/p' "$HOST" 2>/dev/null)
ISO_STORAGE=$(sed -n 's/^ISO_STORAGE=\([A-Za-z0-9_-][A-Za-z0-9_-]*\).*/\1/p' "$HOST" 2>/dev/null)
WRAPPER_MIRROR_ROOT=$(sed -n 's/^MIRROR_ROOT=\([^ #][^ ]*\).*/\1/p' "$HOST" 2>/dev/null)
if [ -z "$TEMPLATE_VMID" ] || [ -z "$ISO_STORAGE" ]; then
  echo "selftest: cannot read TEMPLATE_VMID/ISO_STORAGE from $HOST (wrapper not installed?)" >&2
  exit 1
fi
# 可选参数：CI 池里的测试 VMID（只走校验路径，不会真建 VM）；默认 950 在 900-999 内。
VMID=${1:-950}
case "$VMID" in
  [9][0-9][0-9]) : ;;
  *) echo "selftest: VMID must be in 900-999 (the CI pool), got '$VMID'" >&2; exit 1 ;;
esac
if [ "$VMID" = "$TEMPLATE_VMID" ]; then
  echo "selftest: VMID must differ from TEMPLATE_VMID ($TEMPLATE_VMID)" >&2
  exit 1
fi
command -v python3 >/dev/null 2>&1 || { echo "selftest: python3 is required for the slow-write mirror probe" >&2; exit 1; }
pass=0
fail=0
# 失败/中断时清掉本轮创建的临时对象（名字都带 STAMP，不会撞到别人的）。
MIRROR="" BIG="" ISO="" BIGIN=""
cleanup() { local f; for f in "$MIRROR" "$BIG" "$ISO" "$BIGIN"; do [ -n "$f" ] && rm -f -- "$f"; done; }
trap cleanup EXIT

ok() { if [ "$1" -eq 0 ]; then pass=$((pass + 1)); else echo "FAIL(expect 0): $2"; fail=$((fail + 1)); fi; }
bad() { if [ "$1" -eq 65 ] || [ "$1" -eq 66 ]; then pass=$((pass + 1)); else echo "FAIL(expect 65/66): $2 -> $1"; fail=$((fail + 1)); fi; }

run() { local verb=$1 input=$2; printf '%s' "$input" | SSH_ORIGINAL_COMMAND=$verb "$HOST" >/dev/null 2>&1; echo $?; }
out() { local verb=$1 input=$2; printf '%s' "$input" | SSH_ORIGINAL_COMMAND=$verb "$HOST" 2>/dev/null; }

ok "$(run qm-list '')" "qm-list"
# sudoers 的 env_keep SSH_ORIGINAL_COMMAND 是强制命令链的一环：sudo 默认 env_reset 会把它
# 丢掉，wrapper 只会报 missing verb。直接调 $HOST 测不到这一环（评审 P3-4）。
# stdin 必须给 /dev/null：wrapper 在执行任何行式动词前都会先把 stdin 读进参数块（1 MiB 上限）
# 直到 EOF。不给的话，交互终端上这一句会一直读到 EOF（Ctrl-D；期间敲进去的每一行都会让它变成
# 「extra input line」失败）；把 selftest.sh 喂给 `bash -s` 更糟——wrapper 会把还没执行的脚本
# 当 stdin 读掉，本检查报 FAIL 且后面的用例整段不跑。
if command -v runuser >/dev/null 2>&1 && id pve-ci >/dev/null 2>&1; then
  if runuser -u pve-ci -- env SSH_ORIGINAL_COMMAND=qm-list sudo -n "$HOST" >/dev/null 2>&1 </dev/null; then
    pass=$((pass + 1))
  else
    echo "FAIL: sudoers env_keep SSH_ORIGINAL_COMMAND (sudo -n $HOST as pve-ci)"; fail=$((fail + 1))
  fi
else
  echo "selftest: SKIP sudoers env_keep check (runuser or pve-ci account missing)"
fi
ok "$(run qm-config "$TEMPLATE_VMID"$'\n')" "qm-config template"
ok "$(run qm-status "$TEMPLATE_VMID"$'\n')" "qm-status template"
ok "$(run pvesh-get $'/nodes/'"$NODE"$'/status\n')" "pvesh-get node status"
ok "$(run pvesm-list "$ISO_STORAGE"$'\n')" "pvesm-list iso storage"
ok "$(run pvesm-path "${ISO_STORAGE}:iso/ci-selftest.iso"$'\n')" "pvesm-path"
ok "$(run lvs '')" "lvs"
ok "$(run vgs '')" "vgs"
ok "$(run thin-water '')" "thin-water"

MIRROR_ROOT=${PVE_CI_MIRROR_ROOT:-${WRAPPER_MIRROR_ROOT:-/mnt/pve/hdd}}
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
ok "$(run iso-path "${ISO_STORAGE}:iso/ci-selftest-missing-$STAMP.iso"$'\n')" "iso-path before upload"
ok "$(run iso-alloc "${ISO_STORAGE}:iso/$ISO_NAME"$'\n100000\n')" "iso-alloc"
if [ "$(stat -c %s "$ISO" 2>/dev/null)" = "100000" ]; then pass=$((pass + 1)); else echo "FAIL: iso-alloc size"; fail=$((fail + 1)); fi
bad "$(run iso-alloc "${ISO_STORAGE}:iso/$ISO_NAME"$'\n100000\n')" "iso-alloc existing"
ok "$(run iso-put "${ISO_STORAGE}:iso/$ISO_NAME 5"$'\nhello')" "iso-put"
ok "$(run iso-path "${ISO_STORAGE}:iso/$ISO_NAME"$'\n')" "iso-path"
ok "$(run iso-delete "$ISO
")" "iso-delete"

bad "$(run qm-config $'100\n')" "qm-config 100"
bad "$(run qm-status "$TEMPLATE_VMID"$'\nextra\n')" "extra input line"
bad "$(run qm-clone "$TEMPLATE_VMID"$'\nci-x\nd\n')" "clone onto template vmid"
bad "$(run qm-clone "$VMID"$'\nBAD\nd\n')" "bad clone name"
bad "$(run qm-destroy "$TEMPLATE_VMID"$'\n0\n')" "destroy template vmid"
bad "$(run qm-set-tags "$TEMPLATE_VMID"$'\ntag\n')" "set tags on template"
bad "$(run 'qm;rm' '')" "compound verb"
bad "$(run qm-set-tags "$VMID"$'\na b\n')" "tags with space"
bad "$(run qm-set-scsi-iso "$VMID"$'\n${ISO_STORAGE}:iso/evil.iso\n')" "bad iso volid"
bad "$(run iso-delete $'100:iso/x\n')" "iso-delete outside"
bad "$(run sha256 $'/etc/shadow\n')" "sha256 outside mirror root"
bad "$(run exposure-probe $'8.8.8.8\n')" "exposure probe outside CI net"
bad "$(run qm-guest-exec "$VMID"$'\n0\n0\n2\na\nb\nc\n')" "guest exec extra argv"
bad "$(run qm-guest-exec "$VMID"$'\n0\n0\n65\nx\n')" "guest exec argc over 64"
bad "$(run qm-guest-exec "$VMID"$'\n0\n0\n1\na;b\n')" "guest exec bad arg"
bad "$(run qm-guest-exec-status "$VMID"$'\nabc\n')" "bad pid"
bad "$(run pvesh-get $'/nodes/'"$NODE"$'/status\nextra\n')" "pvesh extra line"
bad "$(run iso-put "${ISO_STORAGE}:iso/ci-selftest2-$STAMP.iso 10"$'\nhi')" "iso-put size mismatch"
echo "selftest: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
