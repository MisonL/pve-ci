# pve-ci 单机部署（PVE LXC）

一期部署形态：一个 Debian 12/13 LXC（2C/2G/30G），单进程 `pve-ci server` 独占状态目录。
构建机（Windows CI）与 PVE 宿主按 `deploy/pve-host/` 的 wrapper/sudoers 说明准备。

## 1. 账号与目录

```sh
useradd --system --home /var/lib/pve-ci --shell /usr/sbin/nologin pve-ci
install -d -o pve-ci -g pve-ci -m 0700 /var/lib/pve-ci
install -d -o pve-ci -g pve-ci -m 0700 /etc/pve-ci
install -d -o pve-ci -g pve-ci -m 0700 /var/backups/pve-ci
install -d -m 0755 /usr/local/lib/pve-ci
```

## 2. 二进制与配置

```sh
make build
install -m 0755 dist/pve-ci /usr/local/bin/pve-ci
install -o pve-ci -g pve-ci -m 0600 deploy/lxc/config.example.json /etc/pve-ci/default.json   # 按环境改
install -m 0644 deploy/lxc/pve-ci.service /etc/systemd/system/
install -m 0644 deploy/lxc/pve-ci-backup.service /etc/systemd/system/
install -m 0644 deploy/lxc/pve-ci-backup.timer /etc/systemd/system/
install -m 0644 deploy/lxc/pve-ci-alert@.service /etc/systemd/system/
install -m 0755 deploy/lxc/backup.sh deploy/lxc/tls.sh /usr/local/lib/pve-ci/
```

`config.example.json` 里 `tlsCert`/`tlsKey` 指向 `/etc/pve-ci/server.{crt,key}`，**首次启动前必须先生成证书**，
否则 `ListenAndServeTLS` 因缺文件直接失败。用 `pve-ci` 用户生成（私钥自动归它所有）：

```sh
sudo -u pve-ci /usr/local/lib/pve-ci/tls.sh "$(hostname -f)" 825 /etc/pve-ci
# 非回环地址缺 TLS 时 server 拒绝启动（明文监听只允许 loopback）
```

`addr` 默认 `127.0.0.1:8165`；对团队开放时把 `addr` 改成 `0.0.0.0:8165` 或管理地址（TLS 已在上面生成）。
客户端首次连接需带 `--cacert /etc/pve-ci/server.crt` 或把证书装入系统信任库。

### 2.1 SSH 密钥与 known_hosts

`identityFile`（`/var/lib/pve-ci/id_ed25519`）与 `knownHosts`（`/etc/pve-ci/known_hosts`）不会自动生成：

```sh
# 控制器以 pve-ci 身份生成一把专用 key（PVE 宿主与 Windows 构建机共用）
sudo -u pve-ci ssh-keygen -t ed25519 -N "" -f /var/lib/pve-ci/id_ed25519
# 公钥分别装到：PVE 宿主 pve-ci 账号（受限 wrapper）与构建机 svc-ci 账号 authorized_keys
sudo -u pve-ci cat /var/lib/pve-ci/id_ed25519.pub

# known_hosts 先按真实主机端口抓取，再离线核对指纹（不要关 StrictHostKeyChecking）
{
  ssh-keyscan -p 8164 -t ed25519 <pve-host> 2>/dev/null
  ssh-keyscan -p 8165 -t ed25519 <build-host> 2>/dev/null
} | sudo -u pve-ci tee /etc/pve-ci/known_hosts >/dev/null
sudo -u pve-ci chmod 0600 /etc/pve-ci/known_hosts
```

用 `ssh -i /var/lib/pve-ci/id_ed25519 -o UserKnownHostsFile=/etc/pve-ci/known_hosts -p 8164 pve-ci@<pve-host> qm-list </dev/null`
做一次连通性验证（应返回 `qm list` 输出）。

## 3. 建库与首个管理员

```sh
# 显式迁移（幂等）；启动不会自动迁移
sudo -u pve-ci PVE_CI_STATE_DIR=/var/lib/pve-ci pve-ci server migrate

# 无 admin 时离线建号（server 必须停止；离线路径会持写锁）
sudo -u pve-ci PVE_CI_STATE_DIR=/var/lib/pve-ci \
  pve-ci user add --offline --state-dir /var/lib/pve-ci --name admin --org admin
```

## 4. 启动与客户端

```sh
systemctl daemon-reload
systemctl enable --now pve-ci.service
systemctl enable --now pve-ci-backup.timer   # 每天 03:30 备份，Persistent=true 补跑错过的

pve-ci login --server https://pve-ci.example:8165 --cacert /etc/pve-ci/server.crt --name admin
pve-ci project create --id hello-win --name hello-win
pve-ci cluster add --id c1 --node pve-node-1
pve-ci config publish --project hello-win --file examples/hello-win/ci.json
pve-ci snapshot upload --project hello-win --file /tmp/src.tar
pve-ci run submit --project hello-win --tar-sha <sha> --config-sha <sha> --force
pve-ci run wait --run-id <id> --timeout 15m
```

## 5. 备份与恢复

- 备份落点必须在独立卷/远端：`pve-ci-backup.timer` 每天 03:30 触发 `backup.service`；
  服务失败由 `OnFailure=pve-ci-alert@backup.service` 记入 journal（`OnFailure=` 必须写在
  `[Unit]` 段——systemd 忽略其他段里的这个键）。
- 独立卷的 LXC 做法：在 PVE 宿主上给 CT 挂一个宿主目录作 mp（备份随宿主存储走，
  与 CT rootfs 分离），例如
  `pct set <ctid> -mp0 <pve-data-mount>/<ctid>-backup,mp=/var/backups/pve-ci`；
  单机无独立存储时至少落到宿主文件系统，不要留在 CT 根卷里。
- 备份集布局：每次备份生成一个时间戳目录 `/var/backups/pve-ci/sets/<stamp>/`，内含
  `ci.db`（`sqlite3 .backup` 一致性备份）与 `state/`（状态目录镜像，排除 work/logs/rolling db），
  **DB 与 state 永远同处一个备份集**；目录 0700、文件 0600。成功后按
  `PVE_CI_BACKUP_RETAIN_DAYS`（默认 30）清理旧备份集。
- 加密：把 `PVE_CI_BACKUP_AGE_RECIPIENT=age1...` 写进 `/etc/pve-ci/backup.env`（0600，属主 pve-ci），
  `pve-ci-backup.service` 通过 `EnvironmentFile` 读取；加密模式备份集里只有 `backup.tar.gz.age`。
  收件人已配置但 `age` 未安装时备份直接失败，不会静默退回明文。
- 非 root 的 bind mount：`/var/backups/pve-ci` 由 pve-ci 账户写入（unprivileged LXC 下 UID 映射不同），
  先确认 `sudo -u pve-ci test -w /var/backups/pve-ci`，否则脚本会以 “not writable” 失败；
  必要时 `chown -R <container-root-mapped-uid>:<gid> <pve-data-mount>/<ctid>-backup`。
- 恢复演练（在隔离 LXC 上；**只从同一个备份集取 DB 与 state**）：恢复是破坏性操作，先在隔离 LXC 演练。
  下面这段脚本 **先验证再停服务**：解密、完整性、迁移校验都在临时目录完成，任何一步失败线上服务仍在跑、
  `/var/lib/pve-ci` 一个字节都不动；校验通过后才 `systemctl stop`（停服务失败即中止）。
  切换前旧现场整体移到 `PREV_DIR` 保留（确认新实例健康后再手工删除，不自动删）；切换后以
  `/readyz` 轮询确认新实例真正就绪（`systemctl start` 对 `Type=simple` 只代表进程拉起），
  chown、启动或就绪失败自动回滚（新目录挪到 `/var/lib/pve-ci.failed-restore-*` 留证、旧现场复位并尝试拉起旧实例）。
  全新容器（没有 `/var/lib/pve-ci`）同样可用：直接放入新状态目录。

```sh
#!/bin/bash
# 写成文件后用 bash 执行（整段粘进交互式 root shell 时 set -e/trap 会接管你的会话）。
# 用法：bash restore-drill.sh <备份集目录>
set -euo pipefail
SET=${1:?usage: restore-drill.sh <backup-set-dir>}
HEALTH_HOST=$(hostname -f)
# 就绪探测地址：对应 config 的 addr(127.0.0.1:8165) 与 tls.sh 生成的证书主机名。
HEALTH_URL="https://$HEALTH_HOST:8165/readyz"
PREV_DIR=""
tmp=$(mktemp -d) || { echo "restore: mktemp failed" >&2; exit 1; }
chmod 711 "$tmp"
# 信号只清理临时目录并以非零退出：不能让被中断的脚本继续走完替换步骤。
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
if [ -f "$SET/backup.tar.gz.age" ]; then
  # 加密集：先单独解密并核对退出码，再单独解包（pipeline 只看最后一条命令的退出码，
  # `age | tar` 会把 age 失败吞成 0）。
  mkdir "$tmp/set"
  age -d -i /root/keys/pve-ci-backup.age -o "$tmp/backup.tar.gz" "$SET/backup.tar.gz.age" ||
    { echo "restore: age decrypt failed" >&2; exit 1; }
  tar -xzf "$tmp/backup.tar.gz" -C "$tmp/set" || { echo "restore: unpack failed" >&2; exit 1; }
  SET="$tmp/set"
fi
# 1) 验证备份集完整：DB、配套 state（含 HMAC key）必须同时存在。
[ -s "$SET/ci.db" ] && [ -s "$SET/state/reap-hmac.key" ] || { echo "restore: incomplete set" >&2; exit 1; }
# set -o pipefail：sqlite3 失败（磁盘错/损坏）时 grep 无输入返回 1，两者都会触发中止。
sqlite3 "$SET/ci.db" "PRAGMA integrity_check;" | grep -qx ok || { echo "restore: integrity_check failed" >&2; exit 1; }
# 2) 在临时目录组装新状态目录（DB 与 state 只来自同一个备份集）：
#    state 镜像不得带 ci.db-*（WAL/SHM/旧 DB），避免残留 WAL 被回放到恢复后的 DB 上。
mkdir "$tmp/new" || { echo "restore: mkdir failed" >&2; exit 1; }
rsync -a "$SET/state/" "$tmp/new/" --exclude ci.db --exclude ci.db-* --exclude work/ --exclude logs/ ||
  { echo "restore: state copy failed" >&2; exit 1; }
install -o pve-ci -g pve-ci -m 0600 "$SET/ci.db" "$tmp/new/ci.db" ||
  { echo "restore: db install failed" >&2; exit 1; }
chown -R pve-ci:pve-ci "$tmp/new" || { echo "restore: chown failed" >&2; exit 1; }
# 3) 在临时副本上跑 migrate 验证：校验 schema 与 key 可读，并打印 key 指纹。
#    与备份时记录的 hmacFingerprint 人工核对（密钥必须来自同一个备份集）。
#    以上全部只读备份集、只写临时目录；校验失败时线上服务仍在跑、/var/lib/pve-ci 未动。
sudo -u pve-ci PVE_CI_STATE_DIR="$tmp/new" pve-ci server migrate || { echo "restore: migrate check failed" >&2; exit 1; }
sqlite3 "$tmp/new/ci.db" "PRAGMA integrity_check;" | grep -qx ok || { echo "restore: post-migrate check failed" >&2; exit 1; }
# 4) 全部校验通过后才停服务并切换；停服务失败必须中止（服务还在写状态目录时替换会撕裂 DB 与 state）。
systemctl stop pve-ci.service || { echo "restore: stop failed (service still running), aborting" >&2; exit 1; }
if [ -e /var/lib/pve-ci ]; then
  PREV_DIR="/var/lib/pve-ci.pre-restore-$(date -u +%Y%m%dT%H%M%SZ)-$$"
  mv /var/lib/pve-ci "$PREV_DIR" || { echo "restore: could not move aside the current state dir" >&2; exit 1; }
  if ! mv "$tmp/new" /var/lib/pve-ci; then
    # 切换第二步失败：立刻把旧现场挪回去，不能让 /var/lib/pve-ci 空着。
    echo "restore: swap-in failed, rolling back to $PREV_DIR" >&2
    mv "$PREV_DIR" /var/lib/pve-ci || echo "restore: ROLLBACK FAILED, state dir still at $PREV_DIR" >&2
    systemctl start pve-ci.service || echo "restore: old service did not restart; run: systemctl start pve-ci.service" >&2
    exit 1
  fi
else
  # 全新容器（没有旧状态目录）：直接放入，无旧现场可回滚。
  mv "$tmp/new" /var/lib/pve-ci || { echo "restore: swap-in failed (no previous state)" >&2; exit 1; }
fi
# 就绪探测：systemctl start 对 Type=simple 只代表进程拉起，不代表服务已可用。
# --resolve 把证书主机名指到 127.0.0.1，同时仍验证证书链。
wait_ready() {
  local i=0
  while [ "$i" -lt 30 ]; do
    if curl -fsS --max-time 3 --cacert /etc/pve-ci/server.crt \
        --resolve "$HEALTH_HOST:8165:127.0.0.1" "$HEALTH_URL" >/dev/null 2>&1; then
      return 0
    fi
    i=$((i + 1))
    sleep 1
  done
  return 1
}
# 切换后的任何失败都回滚：新目录挪开留证，旧现场复位并尝试拉起旧实例。
rollback() {
  FAILED_DIR="/var/lib/pve-ci.failed-restore-$(date -u +%Y%m%dT%H%M%SZ)-$$"
  if [ -e "$FAILED_DIR" ] || ! mv /var/lib/pve-ci "$FAILED_DIR" 2>/dev/null || [ -e /var/lib/pve-ci ]; then
    echo "restore: ROLLBACK ABORTED: could not move the failed state dir aside." >&2
    echo "  /var/lib/pve-ci 仍是未验证的新状态；旧现场在 ${PREV_DIR:-（无）}。请手工停服务、把旧现场换回 /var/lib/pve-ci 后再 systemctl start。" >&2
    return 1
  fi
  if [ -z "$PREV_DIR" ]; then
    echo "restore: rolled back (failed attempt kept at $FAILED_DIR); no previous state dir existed" >&2
    return 0
  fi
  if ! mv "$PREV_DIR" /var/lib/pve-ci; then
    echo "restore: ROLLBACK FAILED, old state dir still at $PREV_DIR" >&2
    return 1
  fi
  if systemctl start pve-ci.service && wait_ready; then
    echo "restore: rolled back to previous state (failed attempt kept at $FAILED_DIR)" >&2
  else
    echo "restore: old state restored at /var/lib/pve-ci but old service failed to start/ready" >&2
  fi
}
if ! chown -R pve-ci:pve-ci /var/lib/pve-ci; then
  echo "restore: chown after swap failed, rolling back" >&2
  rollback || true
  exit 1
fi
if ! systemctl start pve-ci.service; then
  echo "restore: service failed to start, rolling back" >&2
  rollback || true
  exit 1
fi
if ! wait_ready; then
  echo "restore: service did not become ready at $HEALTH_URL within 30s, rolling back" >&2
  rollback || true
  exit 1
fi
# 观察健康后手工清理旧现场与失败现场（PREV_DIR 为空则跳过）：
#   rm -rf -- "$PREV_DIR" /var/lib/pve-ci.failed-restore-*
```

## 6. 升级与回滚

1. 停服务前先确认没有运行中的 run（`pve-ci run wait` / `status`）。
2. 新版本二进制 + `server migrate`（幂等）→ 启动；数据库结构只做 expand 兼容变更。
3. 回滚：恢复上一版二进制即可；若迁移已写新列，旧版应仍可读（一期 schema 只增不改）。
4. macOS 上的 v1 launchd/scheduler 仅服务旧 CLI 流程，与 LXC server 无关；
   两者不要共用状态目录。

## 7. 安全边界

- `pve-ci-host` wrapper + sudoers `env_keep SSH_ORIGINAL_COMMAND`；客户端不得绕过 CLI 直接 ssh/qm/pvesh。
- 构建机 `lan` 模式下防火墙按 `deploy/pve-host` 说明放行；共享网络上残余风险见 SECURITY。
- 密钥 `<stateDir>/reap-hmac.key` 0600、属主 pve-ci；`server migrate` 会打印指纹，备份对账用。
