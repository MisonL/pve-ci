#!/bin/sh
# pve-ci 状态备份：每次生成一个时间戳备份集（DB + 归档/账本/HMAC 状态目录同处），
# 目录 0700、文件 0600；备份成功后按保留天数清理旧备份集。
#   PVE_CI_BACKUP_AGE_RECIPIENT=age1... /usr/local/lib/pve-ci/backup.sh /var/lib/pve-ci /var/backups/pve-ci
# 备份集布局（恢复时 DB 与 state 必须来自同一目录）：
#   sets/<stamp>/ci.db + state/                 明文模式
#   sets/<stamp>/backup.tar.gz.age              加密模式（内含 ci.db + state/）
set -eu
umask 077

STATE_DIR=${1:-/var/lib/pve-ci}
DEST=${2:-/var/backups/pve-ci}
RETAIN_DAYS=${PVE_CI_BACKUP_RETAIN_DAYS:-30}
# 保留期必须在动手前校验：这后面有 `find -mtime +N` 的算术展开。
#   - abc：算术报错，而此时新备份集已经装好，脚本以 1 退出 —— OnFailure 报「备份失败」，
#     实际备份是好的，且这一轮的旧集清理被跳过。
#   - 0 或负数：`-mtime +-1` 匹配一切，retention 会把整个 sets/ 删光。
case "$RETAIN_DAYS" in
  ''|*[!0-9]*)
    echo "backup: PVE_CI_BACKUP_RETAIN_DAYS must be a positive integer, got '$RETAIN_DAYS'" >&2
    exit 1
    ;;
esac
if [ "$RETAIN_DAYS" -lt 1 ]; then
  echo "backup: PVE_CI_BACKUP_RETAIN_DAYS must be >= 1 (0 would prune every backup set), got '$RETAIN_DAYS'" >&2
  exit 1
fi
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
SETS="$DEST/sets"

# 前置工具先查：缺 sqlite3/rsync 时此前要到备份中途才失败（timer 每天 03:30 静默失败，
# 直到需要恢复才发现没有可用备份）。
for tool in sqlite3 rsync find sha256sum; do
  command -v "$tool" >/dev/null 2>&1 || { echo "backup: required tool not found: $tool (install it, see deploy/lxc/install.md)" >&2; exit 1; }
done
[ -f "$STATE_DIR/ci.db" ] || { echo "backup: $STATE_DIR/ci.db not found" >&2; exit 1; }
# 非 root 运行时（unprivileged LXC + 主机 bind mount）最容易踩 UID 映射：
# 目录创建与可写性检查给出明确原因，不要把 mkdir/chmod 的裸报错留给 journal。
mkdir -p "$SETS" 2>/dev/null || { echo "backup: cannot create $SETS (check mount/ownership/uid mapping)" >&2; exit 1; }
[ -w "$SETS" ] || { echo "backup: $SETS not writable (check mount/uid mapping)" >&2; exit 1; }
chmod 700 "$DEST" "$SETS" 2>/dev/null || echo "backup: WARNING: could not tighten permissions on $DEST" >&2

# 临时目录用 mktemp -d：固定 `.tmp-$STAMP`（秒级时间戳）在同秒两次备份时会互相
# rm -rf（手动补跑撞上 timer），且名字可预测。mktemp 的 0700 归一由 umask 077 保证。
TMP=$(mktemp -d "$SETS/.tmp-XXXXXX")
trap 'rm -rf -- "$TMP"' EXIT
# INT/TERM 只清理不退出会让脚本继续跑到下一个阶段（用半截临时目录做备份集）：
# 清理后按信号语义退出。
trap 'rm -rf -- "$TMP"; exit 130' INT
trap 'rm -rf -- "$TMP"; exit 143' TERM

# 备份集含 reap-hmac.key 与口令/令牌哈希：默认放 /var/backups/pve-ci 时与状态目录同卷，
# 状态卷损坏会一起带走。至少先提示；PVE_CI_BACKUP_REQUIRE_SEPARATE_VOL=1 时直接拒绝出包。
state_dev=$(stat -c %d "$STATE_DIR" 2>/dev/null || true)
dest_dev=$(stat -c %d "$DEST" 2>/dev/null || true)
if [ -n "$state_dev" ] && [ "$state_dev" = "$dest_dev" ]; then
  echo "backup: WARNING: $DEST is on the same filesystem as $STATE_DIR; a lost state volume also loses the backups (mount an independent volume)" >&2
  if [ "${PVE_CI_BACKUP_REQUIRE_SEPARATE_VOL:-0}" = 1 ]; then
    echo "backup: refusing to write backup on the same volume as state (PVE_CI_BACKUP_REQUIRE_SEPARATE_VOL=1)" >&2
    exit 1
  fi
fi

# 时点语义：先取 DB、再镜像文件。DB 是权威视图，文件镜像只会比 DB 新（多出的归档/账本
# 记录是无引用残留，GC 会收）；反序（文件旧、DB 新）会让恢复后的 DB 引用不存在的归档。
# 两次操作之间不可能原子，这一点在 install.md 的恢复说明里写明。

# 1) SQLite 一致性备份 + 完整性校验（写事务进行中也可用）。
# sqlite3 的 dot 命令自己解析参数：路径里的单引号会提前结束引号（`''` 不是它的转义），
# 备份目标因此不能用引号包裹路径。改成进入临时目录、只传相对文件名，彻底绕开解析差异。
STATE_ABS=$(cd -- "$STATE_DIR" && pwd)
( cd -- "$TMP" && sqlite3 "$STATE_ABS/ci.db" ".backup ci.db" )
sqlite3 "$TMP/ci.db" "PRAGMA integrity_check;" | grep -qx ok || { echo "backup: integrity_check failed" >&2; exit 1; }
chmod 600 "$TMP/ci.db"

# 2) 文件镜像：不含数据库（已单独一致性备份）、不含运行中工作区与滚动日志。
mkdir -p "$TMP/state"
# ledger.jsonl.head 是账本的链尾锚点：它和 ledger.jsonl 是两次独立读取，运行中备份
# 会得到「账本 seq=N、锚点 seq=N+1」，恢复后账本判定锚点超前（fail-closed）。锚点缺失
# 本来就是良性（旧文件/降级模式），所以备份时直接排除它，让恢复端从账本重建。
rsync -a \
  --exclude 'ci.db' --exclude 'ci.db-*' \
  --exclude 'work/' --exclude 'logs/' --exclude 'runner-*.jsonl' \
  --exclude 'ledger.jsonl.head' \
  --exclude 'staging-*' --exclude 'ci-*.iso' \
  "$STATE_DIR/" "$TMP/state/"
# 配置、TLS 私钥/证书与 known_hosts 不在状态目录里，但恢复时缺了它们就跑不起来：
# 它们在 /etc/pve-ci（服务实际的 knownHosts 也是这里的 known_hosts，见 config.example.json）。
# 读不到要显式告警（不能静默跳过）；部分文件不可读时 rsync 返回 23，备份集里是残缺副本。
if [ -d /etc/pve-ci ]; then
  if [ ! -r /etc/pve-ci ]; then
    echo "backup: WARNING: /etc/pve-ci is not readable; config/TLS/known_hosts omitted from this set" >&2
  else
    mkdir -p "$TMP/state/etc-pve-ci"
    if rsync -a /etc/pve-ci/ "$TMP/state/etc-pve-ci/"; then
      echo "backup: included /etc/pve-ci" >&2
    else
      echo "backup: WARNING: /etc/pve-ci partially mirrored (some files unreadable); this set may not restore as-is" >&2
    fi
  fi
fi
chmod -R go-rwx "$TMP/state"

# HMAC key 指纹写进备份集（sha256(key 文件字节)，与 secrets.Key.Fingerprint 同算法）：
# 恢复端拿 `pve-ci server migrate` 打印的 hmacFingerprint= 直接对账，证明恢复出的 key 就是
# 备份时那把（不是同目录里别的 key 或新铸造的 key）。指纹不是密钥，可以随集明文存放。
if [ -f "$TMP/state/reap-hmac.key" ]; then
  if ! ( cd "$TMP/state" && sha256sum reap-hmac.key | cut -d' ' -f1 ) > "$TMP/hmacFingerprint"; then
    echo "backup: sha256sum of reap-hmac.key failed" >&2
    exit 1
  fi
  chmod 600 "$TMP/hmacFingerprint"
else
  echo "backup: WARNING: $STATE_DIR/reap-hmac.key not found; hmacFingerprint omitted from this set" >&2
fi

# 3) 可选 age 加密：配置了收件人就要求 age 可用，绝不静默退回明文。
if [ -n "${PVE_CI_BACKUP_AGE_RECIPIENT:-}" ]; then
  command -v age >/dev/null 2>&1 || { echo "backup: age recipient set but age not installed" >&2; exit 1; }
  if ! tar -czf "$TMP/backup.tar.gz" -C "$TMP" ci.db state; then
    echo "backup: tar failed" >&2
    exit 1
  fi
  if ! age -r "$PVE_CI_BACKUP_AGE_RECIPIENT" -o "$TMP/backup.tar.gz.age" < "$TMP/backup.tar.gz"; then
    echo "backup: age failed" >&2
    exit 1
  fi
  rm -f -- "$TMP/backup.tar.gz"
  [ -s "$TMP/backup.tar.gz.age" ] || { echo "backup: empty age archive" >&2; exit 1; }
  chmod 600 "$TMP/backup.tar.gz.age"
  rm -rf -- "$TMP/ci.db" "$TMP/state"
fi

# 4) 整个备份集原子就位（只 mv 同目录内的完整临时目录），再清旧备份集。
FINAL="$SETS/$STAMP"
n=1
while [ -e "$FINAL" ]; do
  n=$((n + 1))
  FINAL="$SETS/$STAMP-$n"
done
mv "$TMP" "$FINAL"
trap - EXIT INT TERM
chmod 700 "$FINAL"
# 旧版本布局（dest/state、dest/state.old、dest/ci-*.db）没有配对语义。升级后的第一份
# 新备份就位后不直接删除旧文件，而是整体挪进 legacy-<stamp>/ 保留一个保留周期（0700），
# 避免新格式尚未被验证前就销毁唯一可恢复的旧备份；到期由同一个 retention 步骤清理。
if [ -e "$DEST/state" ] || [ -e "$DEST/state.old" ] || ls "$DEST"/ci-*.db >/dev/null 2>&1; then
  LEGACY="$DEST/legacy-$STAMP"
  n=1
  while [ -e "$LEGACY" ]; do n=$((n + 1)); LEGACY="$DEST/legacy-$STAMP-$n"; done
  mkdir -p "$LEGACY"
  chmod 700 "$LEGACY"
  for p in "$DEST/state" "$DEST/state.old" "$DEST"/ci-*.db; do
    [ -e "$p" ] && mv -- "$p" "$LEGACY"/
  done
fi
# 保留期清理失败要让 systemd OnFailure 看见（不要 2>/dev/null || true 吞掉）。
if ! find "$SETS" -mindepth 1 -maxdepth 1 -type d -name '[0-9]*T*Z*' -mtime +"$((RETAIN_DAYS - 1))" \
  -exec rm -rf -- {} +; then
  echo "backup: retention cleanup of old sets failed" >&2
  exit 1
fi
if ! find "$DEST" -mindepth 1 -maxdepth 1 -type d -name 'legacy-*' -mtime +"$((RETAIN_DAYS - 1))" \
  -exec rm -rf -- {} +; then
  echo "backup: retention cleanup of legacy dirs failed" >&2
  exit 1
fi
# 被 SIGKILL/掉电打断的备份会留下 .tmp-XXXXXX 临时目录（里面有明文 state 与密钥，
# umask 077 只挡住同机其它用户）。正常退出走 trap 清理，这里兜底回收超过 1 天的残留；
# 1 天宽限避免误删正在进行的另一份备份。
if ! find "$SETS" -mindepth 1 -maxdepth 1 -type d -name '.tmp-*' -mtime +1 \
  -exec rm -rf -- {} +; then
  echo "backup: retention cleanup of stale temp dirs failed" >&2
  exit 1
fi
echo "backup: $FINAL"
