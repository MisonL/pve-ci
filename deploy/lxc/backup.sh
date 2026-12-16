#!/bin/sh
# pve-ci 状态备份：SQLite 一致性备份 + 文件镜像；目录 0700、文件 0600。
# 落点必须独立于状态卷（不同磁盘/远端），可选 age 加密：
#   PVE_CI_BACKUP_AGE_RECIPIENT=age1... /usr/local/lib/pve-ci/backup.sh /var/lib/pve-ci /var/backups/pve-ci
set -eu
umask 077

STATE_DIR=${1:-/var/lib/pve-ci}
DEST=${2:-/var/backups/pve-ci}
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
mkdir -p "$DEST"
chmod 700 "$DEST"

if [ ! -f "$STATE_DIR/ci.db" ]; then
  echo "backup: $STATE_DIR/ci.db not found" >&2
  exit 1
fi

DB_TMP="$DEST/ci-$STAMP.db.tmp"
DB_OUT="$DEST/ci-$STAMP.db"
sqlite3 "$STATE_DIR/ci.db" ".backup '$DB_TMP'"
sqlite3 "$DB_TMP" "PRAGMA integrity_check;" | grep -qx ok
mv "$DB_TMP" "$DB_OUT"
chmod 600 "$DB_OUT"

# 文件镜像：不含数据库（已单独一致性备份）、不含运行中工作区与滚动日志。
RSYNC_TMP="$DEST/state.tmp"
rm -rf -- "$RSYNC_TMP"
mkdir -p "$RSYNC_TMP"
rsync -a \
  --exclude 'ci.db' --exclude 'ci.db-*' \
  --exclude 'work/' --exclude 'logs/' --exclude 'runner-*.jsonl' \
  "$STATE_DIR/" "$RSYNC_TMP/"
chmod -R go-rwx "$RSYNC_TMP"

if [ -n "${PVE_CI_BACKUP_AGE_RECIPIENT:-}" ] && command -v age >/dev/null 2>&1; then
  AGE_TAR="$DEST/pve-ci-$STAMP.tar.gz.tmp"
  AGE_OUT="$DEST/pve-ci-$STAMP.tar.gz.age"
  # 先落 tar 再单独加密：/bin/sh 没有 pipefail，管道会吞掉 tar 的失败。
  rm -f -- "$AGE_TAR" "$AGE_OUT"
  if ! tar -czf "$AGE_TAR" -C "$DEST" "$(basename "$DB_OUT")" state.tmp; then
    rm -f -- "$AGE_TAR"
    echo "backup: tar failed" >&2
    exit 1
  fi
  if ! age -r "$PVE_CI_BACKUP_AGE_RECIPIENT" -o "$AGE_OUT" < "$AGE_TAR"; then
    rm -f -- "$AGE_TAR" "$AGE_OUT"
    echo "backup: age failed" >&2
    exit 1
  fi
  rm -f -- "$AGE_TAR"
  if [ ! -s "$AGE_OUT" ]; then
    rm -f -- "$AGE_OUT"
    echo "backup: empty age archive" >&2
    exit 1
  fi
  rm -rf -- "$DB_OUT" "$RSYNC_TMP"
  # 加密备份落地后不留明文镜像（包括切到 age 之前留下的旧镜像）。
  rm -rf -- "$DEST/state" "$DEST/state.old"
  chmod 600 "$AGE_OUT"
  echo "backup: $AGE_OUT"
else
  # 先把旧镜像挪开，新镜像就位后再删；mv 失败则把旧镜像放回，不丢上一份。
  if [ -e "$DEST/state" ]; then
    rm -rf -- "$DEST/state.old"
    mv "$DEST/state" "$DEST/state.old"
  fi
  if mv "$RSYNC_TMP" "$DEST/state"; then
    rm -rf -- "$DEST/state.old"
  else
    if [ -e "$DEST/state.old" ]; then mv "$DEST/state.old" "$DEST/state"; fi
    echo "backup: failed to install $DEST/state" >&2
    exit 1
  fi
  chmod 700 "$DEST/state"
  echo "backup: $DB_OUT + $DEST/state"
fi
