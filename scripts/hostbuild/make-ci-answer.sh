#!/bin/sh
# 从仓库内 ci-answer.xml 生成 ci-answer.iso（安装期答案；根目录仅 autounattend.xml）。
# 用法：make-ci-answer.sh <out.iso>
set -eu
OUT="${1:?out iso path}"
SRC_DIR="$(mktemp -d)"
trap 'rm -rf "$SRC_DIR"' EXIT
cp "$(dirname "$0")/ci-answer.xml" "$SRC_DIR/autounattend.xml"
hdiutil makehybrid -udf -iso -joliet -o "$OUT" "$SRC_DIR" >/dev/null
echo "files:"
(cd "$SRC_DIR" && shasum -a 256 autounattend.xml)
echo "iso:"
shasum -a 256 "$OUT"
