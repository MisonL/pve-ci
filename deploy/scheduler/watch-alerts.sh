#!/bin/sh
# 扫描 durable alert 文件并投递。投递通道由环境决定：macOS 用 osascript 通知，
# 其它环境可设 PVE_CI_ALERT_CMD='curl -fsS -X POST ...' 或邮件命令。
# 只有投递成功的文件才记入 .delivered；没有可用通道或投递失败时保留待投递。
# 没有通道的提示按文件记录在 .no-channel，每个文件只提示一次。
# PVE_CI_ALERT_RETAIN_COUNT/PVE_CI_ALERT_RETAIN_DAYS 控制已投递告警的清理上限，默认 200 个 / 14 天；
# 未投递成功的告警不清理（必须留到投递成功或人工处理）。
set -eu
STATE_DIR="${PVE_CI_STATE_DIR:-$HOME/.local/state/pve-ci}"
ALERTS="$STATE_DIR/alerts"
SEEN="$ALERTS/.delivered"
NO_CHANNEL="$ALERTS/.no-channel"
RETAIN_COUNT="${PVE_CI_ALERT_RETAIN_COUNT:-200}"
RETAIN_DAYS="${PVE_CI_ALERT_RETAIN_DAYS:-14}"
mkdir -p "$ALERTS"
touch "$SEEN" "$NO_CHANNEL"

file_mtime() {
  if stat -c %Y "$1" >/dev/null 2>&1; then
    stat -c %Y "$1"
  else
    stat -f %m "$1"
  fi
}

prune_alerts() {
  case "$RETAIN_COUNT" in
    ''|*[!0-9]*) return 0 ;;
  esac
  case "$RETAIN_DAYS" in
    ''|*[!0-9]*) return 0 ;;
  esac
  command -v date >/dev/null 2>&1 || return 0
  command -v ls >/dev/null 2>&1 || return 0
  command -v stat >/dev/null 2>&1 || return 0
  command -v rm >/dev/null 2>&1 || return 0
  now=$(date +%s 2>/dev/null) || return 0
  cutoff=$((now - RETAIN_DAYS * 86400))
  index=0
  # ls 只列出 alerts 目录的直接 *.json 文件；case 再次约束删除路径，避免越界。
  ls -1dt "$ALERTS"/*.json 2>/dev/null |
    while IFS= read -r f; do
      [ -f "$f" ] || continue
      case "$f" in
        "$ALERTS"/*.json) ;;
        *) continue ;;
      esac
      grep -qxF "$f" "$SEEN" || continue
      index=$((index + 1))
      mtime=$(file_mtime "$f") || continue
      case "$mtime" in
        ''|*[!0-9]*) continue ;;
      esac
      if [ "$index" -gt "$RETAIN_COUNT" ] || [ "$mtime" -lt "$cutoff" ]; then
        rm -f -- "$f"
      fi
    done
  compact_lists
}

# 清掉 .delivered / .no-channel 里指向已不存在文件的记录，避免状态文件只增不减。
compact_lists() {
  for list in "$SEEN" "$NO_CHANNEL"; do
    [ -f "$list" ] || continue
    tmp="$list.tmp.$$"
    : > "$tmp"
    while IFS= read -r p; do
      if [ -f "$p" ]; then printf '%s\n' "$p" >> "$tmp"; fi
    done < "$list"
    chmod 600 "$tmp" 2>/dev/null || true
    mv -f "$tmp" "$list"
  done
}

for f in "$ALERTS"/*.json; do
  [ -e "$f" ] || continue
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
