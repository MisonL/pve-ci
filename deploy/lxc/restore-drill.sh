#!/bin/bash
# pve-ci 恢复演练（deploy/lxc/install.md 的「恢复演练」一节）。
#
# 这份脚本是 install.md 里那段演练流程的唯一出处：文档只描述前置条件与判读，
# 不再复制正文——两处各一份时，真机演练跑的总是文档里那份旧的（一期评审 P2-2）。
#
# 用法：sudo bash restore-drill.sh <备份集目录>
# 必须写成文件后用 bash 执行（整段粘进交互式 root shell 时 set -e/trap 会接管你的会话）。
# 只在隔离 LXC 上以 root 运行。顶部 HEALTH_* / READY_TIMEOUT / AGE_KEY 可用环境覆盖。
# 契约由 internal/config/deploy_test.go 固定（umask、明文副本清理、依赖检查、回滚顺序）。
set -euo pipefail
# 解出来的备份里是 TLS 私钥、id_ed25519 与 reap-hmac.key：默认 umask 022 会让这些文件
# 落盘成 0644，容器里任何本地用户（含被降权攻破的 pve-ci）都能读。全程按 077 建文件。
umask 077
# 就绪探测目标：必须与 /etc/pve-ci/default.json 的 addr 和 tlsCert（及证书 CN，默认 hostname -f）
# 一致；addr 改了端口或证书换了路径时，用对应环境变量覆盖后再跑。
HEALTH_SCHEME=${HEALTH_SCHEME:-https}
HEALTH_HOST=${HEALTH_HOST:-$(hostname -f 2>/dev/null || hostname)}
HEALTH_PORT=${HEALTH_PORT:-8165}
HEALTH_CONNECT_IP=${HEALTH_CONNECT_IP:-127.0.0.1}
HEALTH_CACERT=${HEALTH_CACERT:-/etc/pve-ci/server.crt}
# /readyz 总等待上限（秒）；单次探测受剩余时间约束，整体不会超过这个时限。
READY_TIMEOUT=${READY_TIMEOUT:-60}
# age 私钥（仅加密备份集需要；0600、root only，不随备份集存放）。
AGE_KEY=${AGE_KEY:-/root/keys/pve-ci-backup.age}
SET=${1:?usage: restore-drill.sh <backup-set-dir>}
[ "$READY_TIMEOUT" -gt 0 ] 2>/dev/null || { echo "restore: READY_TIMEOUT must be a positive integer" >&2; exit 1; }
# 就绪探针依赖 curl；缺了就明说，别把"命令不存在"当成"服务不健康"而触发无谓回滚。
command -v curl >/dev/null 2>&1 || { echo "restore: curl is required for the readiness probe (apt-get install -y curl)" >&2; exit 1; }
# 演练还要 sqlite3（完整性校验）、rsync（状态目录同步）与 sudo（降权跑 migrate 校验）：
# 缺任一都要在动手前说清楚，别把"命令不存在"当成"校验失败/同步失败"。
for bin in sqlite3 rsync sudo; do
  command -v "$bin" >/dev/null 2>&1 || { echo "restore: $bin is required by the restore drill (apt-get install -y $bin)" >&2; exit 1; }
done
HEALTH_URL="$HEALTH_SCHEME://$HEALTH_HOST:$HEALTH_PORT/readyz"
PREV_DIR=""
tmp=$(mktemp -d /var/lib/.pve-ci-restore.XXXXXX) || { echo "restore: mktemp failed" >&2; exit 1; }
# 临时目录里会解开包含 reap-hmac.key 与 ci.db 的备份集：默认 0700，不让同机其他
# 用户穿越目录读明文（mktemp 本身已是 0700，显式写在这里防止以后被"方便调试"改掉）。
# 711：pve-ci（非 root）要能穿过 $tmp 进入 $tmp/new 跑 migrate 校验，但既不能列目录
# 也不能读其它同级内容（$tmp/new 自身是 pve-ci 所有、0700）。700 会让迁移校验直接 EACCES。
chmod 711 "$tmp"
# 信号只清理临时目录并以非零退出：不能让被中断的脚本继续走完替换步骤。
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
[ -d "$SET" ] || { echo "restore: backup set dir not found: $SET" >&2; exit 1; }
ORIG_SET="$SET"
if [ -f "$SET/backup.tar.gz.age" ]; then
  # 加密集：先单独解密并核对退出码，再单独解包（pipeline 只看最后一条命令的退出码，
  # `age | tar` 会把 age 失败吞成 0）。
  command -v age >/dev/null 2>&1 || { echo "restore: encrypted set but age is not installed" >&2; exit 1; }
  if [ ! -f "$AGE_KEY" ] || [ ! -r "$AGE_KEY" ]; then
    echo "restore: age identity $AGE_KEY missing or unreadable (expected 0600 root-only; override with AGE_KEY)" >&2
    exit 1
  fi
  # 光"能读"不够：私钥被别的用户可读（0644 等）说明存放不合规，拒绝在这种前提下解密。
  keyperm=$(stat -c '%a %u' "$AGE_KEY" 2>/dev/null) || { echo "restore: could not stat $AGE_KEY" >&2; exit 1; }
  [ "$keyperm" = "600 0" ] || { echo "restore: age identity $AGE_KEY must be mode 0600 and owned by root (found $keyperm)" >&2; exit 1; }
  mkdir "$tmp/set" || { echo "restore: mkdir failed" >&2; exit 1; }
  age -d -i "$AGE_KEY" -o "$tmp/backup.tar.gz" "$SET/backup.tar.gz.age" ||
    { echo "restore: age decrypt failed" >&2; exit 1; }
  tar -xzf "$tmp/backup.tar.gz" -C "$tmp/set" || { echo "restore: unpack failed" >&2; exit 1; }
  # 明文副本用完即删：解包内容随后只以 0600/0700 落在 $tmp 下，明文的整包 tar 没必要
  # 一直躺在 /var/lib 里等下一次演练被人翻到。
  rm -f -- "$tmp/backup.tar.gz"
  SET="$tmp/set"
fi
# 1) 验证备份集完整：DB、配套 state（含 HMAC key）必须同时存在。
[ -s "$SET/ci.db" ] && [ -s "$SET/state/reap-hmac.key" ] || { echo "restore: incomplete set" >&2; exit 1; }
# set -o pipefail：sqlite3 失败（磁盘错/损坏）时 grep 无输入返回 1，两者都会触发中止。
sqlite3 "$SET/ci.db" "PRAGMA integrity_check;" | grep -qx ok || { echo "restore: integrity_check failed" >&2; exit 1; }
# 2) 在临时目录组装新状态目录（DB 与 state 只来自同一个备份集）：
#    state 镜像不得带 ci.db-*（WAL/SHM/旧 DB），避免残留 WAL 被回放到恢复后的 DB 上。
#    --exclude 的匹配串一律加引号，防止在别的当前目录执行时被 shell 当作 glob 展开。
mkdir "$tmp/new" || { echo "restore: mkdir failed" >&2; exit 1; }
rsync -a "$SET/state/" "$tmp/new/" --exclude 'ci.db' --exclude 'ci.db-*' --exclude 'work/' --exclude 'logs/' ||
  { echo "restore: state copy failed" >&2; exit 1; }
install -o pve-ci -g pve-ci -m 0600 "$SET/ci.db" "$tmp/new/ci.db" ||
  { echo "restore: db install failed" >&2; exit 1; }
chown -R pve-ci:pve-ci "$tmp/new" || { echo "restore: chown failed" >&2; exit 1; }
# 3) 在临时副本上跑 migrate 验证：校验 schema 与 key 可读，并打印 key 指纹。
#    backup.sh 把备份时的指纹写进集合（hmacFingerprint，sha256(key 字节)）；这里拿 migrate
#    打印的 hmacFingerprint= 与它对账——不一致说明恢复出的 key 不是备份时那把，直接中止
#    （此时服务仍在跑）。旧备份集没有这个文件时只告警，人工对账。
#    以上全部只读备份集、只写临时目录（唯一的例外见下方：/etc/pve-ci 不存在时在校验通过后
#    才从备份集复位）；校验失败时线上服务仍在跑、/var/lib/pve-ci 与 /etc/pve-ci 未动。
mig_out=$(sudo -u pve-ci PVE_CI_STATE_DIR="$tmp/new" pve-ci server migrate) ||
  { echo "restore: migrate check failed" >&2; exit 1; }
printf '%s\n' "$mig_out"
fp_file=""
if [ -f "$ORIG_SET/hmacFingerprint" ]; then
  fp_file="$ORIG_SET/hmacFingerprint"
elif [ -f "$SET/hmacFingerprint" ]; then
  fp_file="$SET/hmacFingerprint"
fi
if [ -n "$fp_file" ]; then
  want=$(tr -d '[:space:]' < "$fp_file")
  got=$(printf '%s\n' "$mig_out" | sed -n 's/.*hmacFingerprint=\([0-9a-f]\{64\}\).*/\1/p')
  if [ -z "$got" ] || [ "$got" != "$want" ]; then
    echo "restore: hmacFingerprint mismatch (set records '$want', migrate printed '$got'); refusing to continue" >&2
    exit 1
  fi
  echo "restore: hmacFingerprint matches backup set record"
else
  echo "restore: WARNING: backup set has no hmacFingerprint record; verify the key fingerprint manually" >&2
fi
sqlite3 "$tmp/new/ci.db" "PRAGMA integrity_check;" | grep -qx ok || { echo "restore: post-migrate check failed" >&2; exit 1; }
# 全新容器还没有 /etc/pve-ci：校验通过后从备份集复位配置/TLS/known_hosts（缺了 default.json
# 服务起不来）。已存在时**不覆盖**——那是真机或复用容器，覆盖线上配置不是本脚本的职责；
# 需要的文件在备份集 `state/etc-pve-ci/` 里，人工比对后自行安装。
if [ ! -d /etc/pve-ci ] && [ -d "$tmp/new/etc-pve-ci" ]; then
  install -d -o pve-ci -g pve-ci -m 0700 /etc/pve-ci
  if ! rsync -a "$tmp/new/etc-pve-ci/" /etc/pve-ci/; then
    # 刚创建的目标目录在失败时删掉：否则下次演练会因"已存在"跳过复位，留下半份配置。
    rm -rf /etc/pve-ci
    echo "restore: /etc/pve-ci restore failed" >&2
    exit 1
  fi
  chown -R pve-ci:pve-ci /etc/pve-ci
fi
rm -rf "$tmp/new/etc-pve-ci" "$tmp/new/known_hosts" 2>/dev/null || true
# 就绪探测：systemctl start 对 Type=simple 只代表进程拉起，不代表服务已可用。
# --resolve 把证书主机名指到 HEALTH_CONNECT_IP，同时仍验证证书链。
wait_ready() {
  local deadline left mt
  deadline=$((SECONDS + READY_TIMEOUT))
  while :; do
    left=$((deadline - SECONDS))
    [ "$left" -gt 0 ] || return 1
    mt=$left
    [ "$mt" -le 3 ] || mt=3
    if curl -fsS --max-time "$mt" --cacert "$HEALTH_CACERT" \
        --resolve "$HEALTH_HOST:$HEALTH_PORT:$HEALTH_CONNECT_IP" "$HEALTH_URL" >/dev/null 2>&1; then
      return 0
    fi
    left=$((deadline - SECONDS))
    [ "$left" -gt 0 ] || return 1
    sleep 1
  done
}
# 切换后的任何失败都回滚：先停服务（readiness 超时时新进程仍开着状态目录，不先停就挪目录
# 会让进程继续写已移走的路径，且 systemctl start 对 active 单元是 no-op），再把新目录挪开
# 留证、旧现场复位并拉起旧实例、同样做就绪探测。
rollback() {
  if ! systemctl stop pve-ci.service; then
    echo "restore: ROLLBACK ABORTED: could not stop pve-ci.service; unverified state left at /var/lib/pve-ci${PREV_DIR:+; previous state at $PREV_DIR}" >&2
    echo "  manual recovery: systemctl stop pve-ci.service; if /var/lib/pve-ci exists move it aside first" >&2
    echo "  (mv /var/lib/pve-ci /var/lib/pve-ci.manual-$(date -u +%Y%m%dT%H%M%SZ)) — never mv onto an existing directory —" >&2
    echo "  then ${PREV_DIR:+mv $PREV_DIR /var/lib/pve-ci && }systemctl start pve-ci.service" >&2
    return 1
  fi
  local failed kept="no new state dir was present"
  failed="/var/lib/pve-ci.failed-restore-$(date -u +%Y%m%dT%H%M%SZ)-$$"
  if [ -e /var/lib/pve-ci ]; then
    if [ -e "$failed" ] || ! mv /var/lib/pve-ci "$failed" 2>/dev/null || [ -e /var/lib/pve-ci ]; then
      echo "restore: ROLLBACK ABORTED: could not move the failed state dir aside." >&2
      echo "  /var/lib/pve-ci 仍是未验证的新状态；旧现场在 ${PREV_DIR:-（无）}。" >&2
      echo "  手工处置：确认服务已停；先把 /var/lib/pve-ci 挪到一边（mv /var/lib/pve-ci /var/lib/pve-ci.manual-$(date -u +%Y%m%dT%H%M%SZ)），" >&2
      echo "  再把旧现场换回（mv ${PREV_DIR:-<旧现场>} /var/lib/pve-ci）——不能 mv 到已存在的目录，否则会嵌套成 /var/lib/pve-ci/<旧现场名>，" >&2
      echo "  服务启动后看到的仍是未验证状态。" >&2
      return 1
    fi
    kept="failed attempt kept at $failed"
  fi
  if [ -z "$PREV_DIR" ]; then
    echo "restore: rolled back ($kept); no previous state dir existed; service is stopped" >&2
    echo "  manual recovery: confirm the failed attempt, then mv $failed /var/lib/pve-ci and systemctl start pve-ci.service" >&2
    return 0
  fi
  if ! mv "$PREV_DIR" /var/lib/pve-ci; then
    echo "restore: ROLLBACK FAILED: could not move $PREV_DIR back to /var/lib/pve-ci ($kept)" >&2
    echo "  manual recovery: check whether /var/lib/pve-ci still exists; if so move it aside first" >&2
    echo "  (mv /var/lib/pve-ci /var/lib/pve-ci.manual-$(date -u +%Y%m%dT%H%M%SZ)), then mv $PREV_DIR /var/lib/pve-ci" >&2
    echo "  and systemctl start pve-ci.service" >&2
    return 1
  fi
  if systemctl start pve-ci.service && wait_ready; then
    echo "restore: rolled back to previous state ($kept)" >&2
    return 0
  fi
  echo "restore: ROLLBACK INCOMPLETE: previous state restored at /var/lib/pve-ci, but pve-ci.service did not become ready at $HEALTH_URL within ${READY_TIMEOUT}s ($kept)" >&2
  echo "  manual recovery: journalctl -u pve-ci.service; fix the cause, then systemctl start pve-ci.service and check $HEALTH_URL" >&2
  return 1
}
# 4) 全部校验通过后才停服务并切换；停服务失败必须中止（服务还在写状态目录时替换会撕裂 DB 与 state）。
if [ -e /var/lib/pve-ci ]; then
  PREV_DIR="/var/lib/pve-ci.pre-restore-$(date -u +%Y%m%dT%H%M%SZ)-$$"
  # mv 到已存在的目录会变成嵌套；先确认目标名字未被占用（此时服务仍在跑，中止不影响线上）。
  [ ! -e "$PREV_DIR" ] || { echo "restore: $PREV_DIR already exists; move it away first (service not stopped), aborting" >&2; exit 1; }
fi
systemctl stop pve-ci.service || { echo "restore: stop failed (service still running), aborting" >&2; exit 1; }
if [ -n "$PREV_DIR" ]; then
  mv /var/lib/pve-ci "$PREV_DIR" || {
    echo "restore: could not move aside the current state dir; restarting the untouched previous service" >&2
    systemctl start pve-ci.service || echo "restore: also failed to restart pve-ci.service; run: systemctl start pve-ci.service" >&2
    exit 1
  }
  if ! mv "$tmp/new" /var/lib/pve-ci; then
    # 切换第二步失败：交给 rollback 挪开可能残留的半成品、复位旧现场并拉起旧实例。
    echo "restore: swap-in failed, rolling back to $PREV_DIR" >&2
    if ! rollback; then
      echo "restore: ROLLBACK NOT CLEAN; follow the manual recovery steps above before using this host" >&2
    fi
    exit 1
  fi
else
  # 全新容器（没有旧状态目录）：直接放入，无旧现场可回滚。
  mv "$tmp/new" /var/lib/pve-ci || { echo "restore: swap-in failed (no previous state)" >&2; exit 1; }
fi
if ! chown -R pve-ci:pve-ci /var/lib/pve-ci; then
  echo "restore: chown after swap failed, rolling back" >&2
  if ! rollback; then
    echo "restore: ROLLBACK NOT CLEAN; follow the manual recovery steps above before using this host" >&2
  fi
  exit 1
fi
if ! systemctl start pve-ci.service; then
  echo "restore: service failed to start, rolling back" >&2
  if ! rollback; then
    echo "restore: ROLLBACK NOT CLEAN; follow the manual recovery steps above before using this host" >&2
  fi
  exit 1
fi
if ! wait_ready; then
  echo "restore: service did not become ready at $HEALTH_URL (connect $HEALTH_CONNECT_IP:$HEALTH_PORT, cacert $HEALTH_CACERT) within ${READY_TIMEOUT}s, rolling back" >&2
  if ! rollback; then
    echo "restore: ROLLBACK NOT CLEAN; follow the manual recovery steps above before using this host" >&2
  fi
  exit 1
fi
# 观察健康后手工清理旧现场与失败现场（PREV_DIR 为空则跳过）：
#   rm -rf -- "$PREV_DIR" /var/lib/pve-ci.failed-restore-*
# 被 kill -9 等异常中断时可能残留 /var/lib/.pve-ci-restore.* 暂存目录，确认无进程使用后手工删除。
