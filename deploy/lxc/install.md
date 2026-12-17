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
install -m 0644 deploy/lxc/config.example.json /etc/pve-ci/default.json   # 按环境改
install -m 0644 deploy/lxc/pve-ci.service /etc/systemd/system/
install -m 0644 deploy/lxc/pve-ci-backup.service /etc/systemd/system/
install -m 0644 deploy/lxc/pve-ci-backup.timer /etc/systemd/system/
install -m 0644 deploy/lxc/pve-ci-alert@.service /etc/systemd/system/
install -m 0755 deploy/lxc/backup.sh deploy/lxc/tls.sh /usr/local/lib/pve-ci/
```

`addr` 默认 `127.0.0.1:8165`。对团队开放时改 `addr` 并配 `tlsCert`/`tlsKey`：

```sh
/usr/local/lib/pve-ci/tls.sh "$(hostname -f)" 825 /etc/pve-ci
# 非回环地址缺 TLS 时 server 拒绝启动（明文监听只允许 loopback）
```

客户端首次连接需带 `--cacert /etc/pve-ci/server.crt` 或把证书装入系统信任库。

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
  `pct set <ctid> -mp0 /mnt/pve-data/<ctid>-backup,mp=/var/backups/pve-ci`；
  单机无独立存储时至少落到宿主文件系统，不要留在 CT 根卷里。
- 备份内容：`sqlite3 .backup` 一致性库 + 状态目录镜像（排除 work/logs/rolling db）；
  目录 0700、文件 0600。需要加密时设置 `PVE_CI_BACKUP_AGE_RECIPIENT=age1...`。
- 恢复演练（在隔离 LXC 上）：

```sh
systemctl stop pve-ci.service
cp /var/backups/pve-ci/ci-<stamp>.db /var/lib/pve-ci/ci.db
cp -a /var/backups/pve-ci/state/. /var/lib/pve-ci/
sqlite3 /var/lib/pve-ci/ci.db "PRAGMA integrity_check;"   # 期望 ok
sudo -u pve-ci PVE_CI_STATE_DIR=/var/lib/pve-ci pve-ci server migrate
# 对比备份时的 hmacFingerprint 与恢复后 `server migrate` 输出
systemctl start pve-ci.service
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
