#!/usr/bin/env bash
# 通用化审计：源码、脚本、示例与部署文件不得残留内部网段、主机路径、公司数据。
# 命中即退出 1；allowlist 文件列出的路径整体跳过，行尾 `// audit:allow` 可单行豁免。
set -euo pipefail
cd "$(dirname "$0")/.."

ALLOW="scripts/audit-allowlist.txt"
# 审计脚本和本地词表自身的规则文本不算命中；其余源码、部署和文档全部纳入扫描。
SKIP_AUDIT_RULES=(
  'scripts/audit-generic.sh'
  'scripts/audit-local.txt'
)

grep_args=(
  -nE
  -e '(^|[^0-9])(10|172\.(1[6-9]|2[0-9]|3[01])|192\.168)\.[0-9]+\.[0-9]+'
  -e '/Users/[A-Za-z0-9._-]+'
  -e '/home/[A-Za-z0-9._-]+/'
  -e '\\\\Users\\\\[A-Za-z0-9._-]+'
)

LOCAL_RULES='scripts/audit-local.txt'
if [ -e "$LOCAL_RULES" ]; then
  if [ ! -f "$LOCAL_RULES" ]; then
    echo "audit-generic: local pattern file is not a regular file: $LOCAL_RULES" >&2
    exit 1
  fi
  local_pattern_count=0
  while IFS= read -r line || [ -n "$line" ]; do
    line=${line%$'\r'}
    case "$line" in
      ''|\#*) continue ;;
    esac
    grep_args+=(-e "$line")
    local_pattern_count=$((local_pattern_count + 1))
  done < "$LOCAL_RULES"
  echo "audit-generic: loaded $local_pattern_count local pattern(s)"
else
  echo "audit-generic: 未加载本地补充词表（$LOCAL_RULES 不存在）"
fi

file_list=$(mktemp "${TMPDIR:-/tmp}/audit-generic.XXXXXX")
trap 'rm -f "$file_list"' EXIT
find internal cmd deploy scripts examples web skill docs -type f -print0 > "$file_list"

hits=0
files_scanned=0
while IFS= read -r -d '' f; do
  case "$f" in
    "${SKIP_AUDIT_RULES[0]}"|"${SKIP_AUDIT_RULES[1]}") continue ;;
  esac
  if [ -f "$ALLOW" ] && grep -qxF "$f" "$ALLOW"; then
    continue
  fi
  files_scanned=$((files_scanned + 1))
  if out=$(grep "${grep_args[@]}" -- "$f"); then
    filtered=$(printf '%s\n' "$out" | grep -vF -- '// audit:allow' || true)
    if [ -z "$filtered" ]; then
      continue
    fi
    echo "== $f"
    echo "$filtered"
    hits=$((hits + 1))
  else
    status=$?
    if [ "$status" -ne 1 ]; then
      echo "audit-generic: grep failed for $f (exit $status)" >&2
      exit "$status"
    fi
  fi
done < "$file_list"

if [ "$files_scanned" -eq 0 ]; then
  echo 'audit-generic: scanned 0 files' >&2
  exit 1
fi
if [ "$hits" -gt 0 ]; then
  echo "audit-generic: $hits file(s) contain internal data" >&2
  exit 1
fi
echo "audit-generic: clean"
