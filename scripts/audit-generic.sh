#!/bin/sh
# 通用化审计：internal/ 与 cmd/ 的 Go 文件不得残留内部网段、主机路径、公司数据。
# 命中即退出 1；allowlist 文件列出的路径整体跳过，行尾 `// audit:allow` 可单行豁免。
set -eu
cd "$(dirname "$0")/.."

ALLOW="scripts/audit-allowlist.txt"
hits=0
for f in $(find internal cmd -name '*.go' -type f | sort); do
  if [ -f "$ALLOW" ] && grep -qxF "$f" "$ALLOW"; then
    continue
  fi
  if out=$(grep -nE \
      -e '(^|[^0-9])(10|172\.(1[6-9]|2[0-9]|3[01])|192\.168)\.[0-9]+\.[0-9]+' \
      -e '/Users/[A-Za-z0-9._-]+' \
      -e '/home/[A-Za-z0-9._-]+/' \
      -e '\\\\Users\\\\[A-Za-z0-9._-]+' \
      -e '/mnt/pve-data' \
      -e 'pve-manager/9\.3' \
      -e '钱大妈|qdama|QDM[A-Z_]' \
      "$f" | grep -v '// audit:allow'); then
    echo "== $f"
    echo "$out"
    hits=$((hits + 1))
  fi
done
if [ "$hits" -gt 0 ]; then
  echo "audit-generic: $hits file(s) contain internal data" >&2
  exit 1
fi
echo "audit-generic: clean"
