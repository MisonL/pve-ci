#!/bin/sh
# 扫描 durable alert 文件并投递。投递通道由环境决定：macOS 用 osascript 通知，
# 其它环境可设 PVE_CI_ALERT_CMD 或邮件命令。投递命令的 stdin 是告警 JSON 文件内容
# （`sh -c "$PVE_CI_ALERT_CMD" < alert.json`），命令必须读 stdin 才算真投递：
#   PVE_CI_ALERT_CMD='curl -fsS -X POST -H "Content-Type: application/json" --data-binary @- https://ops.example.test/alert'
# 只写 `curl -fsS -X POST URL`（不读 stdin）会投出空正文、仍以 exit 0 记成 delivered。
# 只有投递成功的文件才记入 .delivered；没有可用通道或投递失败时保留待投递。
# 没有通道的提示按文件记录在 .no-channel，每个文件只提示一次。
# PVE_CI_ALERT_RETAIN_COUNT/PVE_CI_ALERT_RETAIN_DAYS 控制已投递告警的清理上限，默认 200 个 / 14 天；
# 未投递成功的告警不清理（必须留到投递成功或人工处理）。
# 两个上限最小按 1 处理：0 会把已投递告警一次清空，现场全丢。
set -eu
STATE_DIR="${PVE_CI_STATE_DIR:-$HOME/.local/state/pve-ci}"
ALERTS="$STATE_DIR/alerts"
SEEN="$ALERTS/.delivered"
NO_CHANNEL="$ALERTS/.no-channel"
RETAIN_COUNT="${PVE_CI_ALERT_RETAIN_COUNT:-200}"
RETAIN_DAYS="${PVE_CI_ALERT_RETAIN_DAYS:-14}"
mkdir -p "$ALERTS"
touch "$SEEN" "$NO_CHANNEL"

# 中间态临时文件登记在这里，退出（含中断）时清掉，不留半截文件。
TMP=""
TMP2=""
cleanup() {
  command -v rm >/dev/null 2>&1 || return 0
  [ -z "${TMP:-}" ] || rm -f -- "$TMP"
  [ -z "${TMP2:-}" ] || rm -f -- "$TMP2"
}
trap cleanup EXIT
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

file_mtime() {
  if stat -c %Y "$1" >/dev/null 2>&1; then
    stat -c %Y "$1"
  else
    stat -f %m "$1"
  fi
}

# .delivered / .no-channel 是按行记录的，文件名里带换行时无法可靠表示。
has_newline() {
  case "$1" in
    *"
"*) return 0 ;;
  esac
  return 1
}

# 临时文件用 mktemp 生成，避免并发两轮互相覆盖；没有 mktemp 时退回 $$ 后缀。
new_temp() {
  if command -v mktemp >/dev/null 2>&1; then
    mktemp "$ALERTS/.tmp.XXXXXX"
  else
    printf '%s.%s\n' "$ALERTS/.tmp" "$$"
  fi
}

# 清掉 .delivered / .no-channel 里指向已不存在文件的记录，避免状态文件只增不减。
compact_lists() {
  command -v mv >/dev/null 2>&1 || return 0
  for list in "$SEEN" "$NO_CHANNEL"; do
    [ -f "$list" ] || continue
    tmp=$(new_temp) || continue
    TMP="$tmp"
    : > "$tmp"
    while IFS= read -r p; do
      [ -n "$p" ] || continue
      if [ -f "$p" ]; then printf '%s\n' "$p" >> "$tmp"; fi
    done < "$list"
    chmod 600 "$tmp" 2>/dev/null || true
    mv -f "$tmp" "$list"
    TMP=""
  done
}

prune_alerts() {
  # 先收缩状态文件：RETAIN_* 配错时也要收缩，否则列表只增不减。
  compact_lists
  case "$RETAIN_COUNT" in
    ''|*[!0-9]*) return 0 ;;
  esac
  case "$RETAIN_DAYS" in
    ''|*[!0-9]*) return 0 ;;
  esac
  command -v date >/dev/null 2>&1 || return 0
  command -v stat >/dev/null 2>&1 || return 0
  command -v sort >/dev/null 2>&1 || return 0
  command -v rm >/dev/null 2>&1 || return 0
  now=$(date +%s 2>/dev/null) || return 0
  count=$RETAIN_COUNT
  [ "$count" -ge 1 ] || count=1
  days=$RETAIN_DAYS
  [ "$days" -ge 1 ] || days=1
  cutoff=$((now - days * 86400))

  tmp=$(new_temp) || return 0
  TMP="$tmp"
  : > "$tmp"
  tab=$(printf '\t')
  # 用 glob 而不是 ls|read：文件名里的空格不会被拆开。
  for f in "$ALERTS"/*.json; do
    [ -f "$f" ] || continue
    case "$f" in
      "$ALERTS"/*.json) ;;
      *) continue ;;
    esac
    has_newline "$f" && continue
    grep -qxF "$f" "$SEEN" || continue
    mtime=$(file_mtime "$f") || continue
    case "$mtime" in
      ''|*[!0-9]*) continue ;;
    esac
    printf '%s\t%s\n' "$mtime" "$f" >> "$tmp"
  done
  if [ ! -s "$tmp" ]; then
    rm -f -- "$tmp"
    TMP=""
    return 0
  fi
  sorted=$(new_temp) || { rm -f -- "$tmp"; TMP=""; return 0; }
  TMP2="$sorted"
  sort -k1,1nr "$tmp" > "$sorted"
  rm -f -- "$tmp"
  TMP=""
  index=0
  while IFS= read -r line; do
    [ -n "$line" ] || continue
    mtime=${line%%"$tab"*}
    f=${line#*"$tab"}
    [ -n "$f" ] || continue
    index=$((index + 1))
    if [ "$index" -gt "$count" ] || [ "$mtime" -lt "$cutoff" ]; then
      rm -f -- "$f"
    fi
  done < "$sorted"
  rm -f -- "$sorted"
  TMP2=""
  # 删完文件后状态文件里的记录又变成悬空的，再收缩一次。
  compact_lists
}

for f in "$ALERTS"/*.json; do
  [ -e "$f" ] || continue
  if has_newline "$f"; then
    echo "skip alert file with newline in name (cannot be recorded): $f" >&2
    continue
  fi
  grep -qxF "$f" "$SEEN" && continue
  echo "ALERT: $(cat "$f")" >&2
  delivered=0
  if [ -n "${PVE_CI_ALERT_CMD:-}" ]; then
    if sh -c "$PVE_CI_ALERT_CMD" < "$f" >/dev/null; then
      delivered=1
    else
      echo "alert delivery command failed, will retry: $f" >&2
    fi
  elif command -v osascript >/dev/null 2>&1; then
    if osascript -e 'display notification "pve-ci precheck/run alert" with title "pve-ci"'; then
      delivered=1
    else
      echo "osascript delivery failed, will retry: $f" >&2
    fi
  else
    if ! grep -qxF "$f" "$NO_CHANNEL"; then
      echo "no alert delivery channel (set PVE_CI_ALERT_CMD), will retry: $f" >&2
      printf '%s\n' "$f" >> "$NO_CHANNEL"
    fi
  fi
  if [ "$delivered" -eq 1 ]; then
    echo "$f" >> "$SEEN"
  fi
done

prune_alerts
