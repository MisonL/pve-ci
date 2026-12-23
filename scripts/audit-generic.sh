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
  'scripts/audit-allowlist.txt'
)

grep_args=(
  -nE
  # 各段必须是合法 octet 且有结束边界，避免把 10.0.26300 这类版本号误判成内网地址。
  # Round-4：补齐 3 段/通配/CIDR/前导零/CGNAT 与 IPv6 ULA/link-local 的写法（原正则漏掉这些）。
  -e '(^|[^0-9.])(10|172\.(1[6-9]|2[0-9]|3[01])|192\.168)\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9]|\*)\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9]|\*)([^0-9*]|$)'
  -e '(^|[^0-9.])0+(10|172\.(1[6-9]|2[0-9]|3[01])|192\.168)\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9]|\*)\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9]|\*)([^0-9*]|$)'
  -e '(^|[^0-9.])172\.(1[6-9]|2[0-9]|3[01])\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9]|\*)([^0-9.*]|$)'
  -e '(^|[^0-9.])192\.168\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9]|\*)([^0-9.*]|$)'
  -e '(^|[^0-9.])(172\.(1[6-9]|2[0-9]|3[01])/(1[2-9]|2[0-9]|3[0-2])|192\.168/(1[6-9]|2[0-9]|3[0-2]))([^0-9]|$)'
  -e '(^|[^0-9.])100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9]|\*)\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9]|\*)([^0-9*]|$)'
  -e '(^|[^0-9a-fA-F:])([fF][cC]|[fF][dD])[0-9a-fA-F]{2}:[0-9a-fA-F:]+'
  -e '(^|[^0-9a-fA-F:])[fF][eE]80:[0-9a-fA-F:]+'
  -e '/Users/[A-Za-z0-9._-]+'
  -e '/home/[A-Za-z0-9._-]+/'
  -e '/Volumes/[A-Za-z0-9._-]+'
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
# 扫描范围是全部纳入版本控制的文件：此前只列 internal cmd deploy scripts examples web skill docs，
# 仓库根（README/SECURITY/CONTRIBUTING/Makefile/VERSION/.gitleaks.toml…）与 .github/ 成了盲区。
# .superpowers/ 是本地 SDD scratch（git-ignored），不进版本控制也就不在审计范围内。
if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  git ls-files -z > "$file_list"
else
  find . -type f -not -path './.git/*' -print0 > "$file_list"
fi

hits=0
files_scanned=0
while IFS= read -r -d '' f; do
  # 索引里的路径可能已从工作区删除（未 git rm），也可能是子模块目录：跳过而非报错。
  [ -f "$f" ] || continue
  case "$f" in
    "${SKIP_AUDIT_RULES[0]}"|"${SKIP_AUDIT_RULES[1]}"|"${SKIP_AUDIT_RULES[2]}") continue ;;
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
