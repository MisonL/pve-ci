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
  tar -czf - -C "$DEST" "$(basename "$DB_OUT")" state.tmp \
    | age -r "$PVE_CI_BACKUP_AGE_RECIPIENT" -o "$DEST/pve-ci-$STAMP.tar.gz.age"
  rm -rf -- "$DB_OUT" "$RSYNC_TMP"
  chmod 600 "$DEST/pve-ci-$STAMP.tar.gz.age"
  echo "backup: $DEST/pve-ci-$STAMP.tar.gz.age"
else
  # 先清掉上一份镜像：目标已存在时 mv 会把 state.tmp 塞进去，套成 state/state.tmp。
  rm -rf -- "$DEST/state"
  mv "$RSYNC_TMP" "$DEST/state"
  chmod 700 "$DEST/state"
  echo "backup: $DB_OUT + $DEST/state"
fi
