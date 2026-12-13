#!/bin/sh
# 扫描 durable alert 文件并投递。投递通道由环境决定：macOS 用 osascript 通知，
# 其它环境可设 PVE_CI_ALERT_CMD='curl -X POST ...' 或邮件命令。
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
  if [ -n "${PVE_CI_ALERT_CMD:-}" ]; then
    sh -c "$PVE_CI_ALERT_CMD" < "$f" || true
  elif command -v osascript >/dev/null 2>&1; then
    osascript -e 'display notification "pve-ci precheck/run alert" with title "pve-ci"' || true
  fi
  echo "$f" >> "$SEEN"
done
