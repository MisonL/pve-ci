#!/bin/sh
# 扫描 durable alert 文件并投递。投递通道由环境决定：macOS 用 osascript 通知，
# 其它环境可设 PVE_CI_ALERT_CMD='curl -fsS -X POST ...' 或邮件命令。
# 只有投递成功的文件才记入 .delivered；没有可用通道或投递失败时保留待投递，下一轮重试。
set -eu
STATE_DIR="${PVE_CI_STATE_DIR:-$HOME/.local/state/pve-ci}"
ALERTS="$STATE_DIR/alerts"
SEEN="$STATE_DIR/alerts/.delivered"
mkdir -p "$ALERTS"
touch "$SEEN"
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
    echo "no alert delivery channel (set PVE_CI_ALERT_CMD), will retry: $f" >&2
  fi
  if [ "$delivered" -eq 1 ]; then
    echo "$f" >> "$SEEN"
  fi
done
