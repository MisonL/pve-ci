#!/bin/sh
# 把服务端日志撑到指定大小（默认 60MiB），用于验证轮转。
# 用法：gen-log.sh <stateDir> [MiB]；随后 systemctl restart pve-ci.service，
# 启动时会检测到超限并立即压缩轮转到 logs/server-*.log.gz。
set -eu
STATE_DIR=${1:?stateDir required}
MIB=${2:-60}
LOG="$STATE_DIR/logs/server.log"
mkdir -p "$(dirname "$LOG")"
LINE='gen-log 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef'
PER=$(( ${#LINE} + 1 ))
NEED=$(( MIB * 1024 * 1024 ))
N=$(( NEED / PER + 1 ))
i=0
: > "$LOG"
while [ "$i" -lt "$N" ]; do
  echo "$LINE"
  i=$((i + 1))
done >> "$LOG"
echo "wrote $(du -h "$LOG" | cut -f1) to $LOG"
echo "now: systemctl restart pve-ci.service && ls $STATE_DIR/logs/"
