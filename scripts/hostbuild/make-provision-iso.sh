#!/bin/sh
# 生成 ci-provision.iso（sysprep 供给盘：ci-unattend.xml + SetupComplete.cmd + watchdog 占位副本）。
# 根目录禁止 autounattend.xml（安装期答案由 ci-answer.iso 承担，sysprep 前必须卸下）。
# 用法：CI_PASS='<口令>' make-provision-iso.sh <out.iso>
set -eu
OUT="${1:?out iso path}"
: "${CI_PASS:?env CI_PASS required}"

HERE="$(cd "$(dirname "$0")" && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

python3 - "$HERE/../guestbuild/ci-unattend.xml.tmpl" "$TMP/ci-unattend.xml" <<'PY'
import os, sys
from xml.sax.saxutils import escape
src, dst = sys.argv[1], sys.argv[2]
text = open(src, encoding="utf-8").read()
text = text.replace("__PASS__", escape(os.environ["CI_PASS"]))
assert "__PASS__" not in text, "unattend: __PASS__ placeholder left unreplaced"
open(dst, "w", encoding="utf-8").write(text)
PY
cp "$HERE/../guestbuild/SetupComplete.cmd" "$TMP/SetupComplete.cmd"
cp "$HERE/../guest/watchdog.ps1" "$TMP/watchdog.ps1"

if [ -e "$TMP/autounattend.xml" ]; then
  echo "refusing: autounattend.xml must not exist on provision ISO" >&2
  exit 1
fi

rm -f "$OUT"
hdiutil makehybrid -udf -iso -joliet -default-volume-name CI-PROVISION -o "$OUT" "$TMP" >/dev/null
echo "files:"
(cd "$TMP" && shasum -a 256 ci-unattend.xml SetupComplete.cmd watchdog.ps1)
echo "iso:"
shasum -a 256 "$OUT"
