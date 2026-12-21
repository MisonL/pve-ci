# pve-ci 单机部署（PVE LXC）

一期部署形态：一个 Debian 12/13 LXC（2C/2G/30G），单进程 `pve-ci server` 独占状态目录。
构建机（Windows CI）与 PVE 宿主按 `deploy/pve-host/` 的 wrapper/sudoers 说明准备。

## 0. 前置条件

宿主侧（PVE）先按 `deploy/pve-host/` 装 wrapper、sudoers 与 `authorized_keys`，并确认
`MIRROR_ROOT` 与 `config.example.json` 的 `mirrorRoot` **逐字一致**（同一绝对路径）。
两份文档只给示例值 `/mnt/pve/ci-mirror`。装错一侧时宿主 wrapper 会拒绝镜像写入：run 本身
不会因此失败（`mirrorEvidence` 只追加 `log_mirror` 事件），但证据镜像会静默缺失——启动探针会在
`server.log` 与审计里报出一次镜像不可用，日常要靠 `pve-ci run events` 里的 `log_mirror` 发现。

LXC 内需要的命令（最小化 Debian 模板不全有）：

| 命令 | 用途 | 安装 |
| --- | --- | --- |
| `sqlite3` | `server migrate`、备份一致性检查、恢复演练 | `apt-get install -y sqlite3` |
| `rsync` | 备份状态镜像、恢复演练 | `apt-get install -y rsync` |
| `curl` | 恢复演练就绪探针 | `apt-get install -y curl` |
| `age` | 仅加密备份集需要（`PVE_CI_BACKUP_AGE_RECIPIENT`） | `apt-get install -y age` |
| `openssh-client` | 备份/恢复的远端复制、宿主 wrapper 的 ssh | `apt-get install -y openssh-client` |
| `ca-certificates` | 系统证书链（访问外部服务时） | 模板通常自带 |
| `sudo` | 部署/恢复演练里的 `sudo -u pve-ci` | `apt-get install -y sudo`（最小模板不一定带） |

`pve-ci` 二进制用 `make build` 产出，见 §2。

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
`tls.sh` 默认把 `hostname -f` 写入证书 CN/SAN（SAN 另含 `IP:127.0.0.1`，仅本机回环可用）。
本机客户端直接用 `https://127.0.0.1:8165`；远端客户端要么先把 `addr` 改成可达地址并让客户端
用证书 CN 访问（hosts/DNS 把该名字解析到 LXC IP），要么给证书加对应 IP SAN。`--cacert` 只解决
CA 信任，仍须使用与证书 CN/SAN 一致的名字。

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

源码 tar 的根目录必须是被测项目目录（tar 解包后 build 步骤从根执行，
`ci.json` 的 `repoDir` 在 server 模式不生效，只作用于 v1 本地流程），
下面的 `tar -C examples/hello-win -cf … .` 即以项目目录为根。

```sh
systemctl daemon-reload
systemctl enable --now pve-ci.service
systemctl enable --now pve-ci-backup.timer   # 每天 03:30 备份，Persistent=true 补跑错过的

# 服务默认只监听 127.0.0.1（`addr`），证书 SAN 含 IP:127.0.0.1：本机就用 127.0.0.1 访问。
# 远端客户端需先把 `addr` 改成可达地址再接 DNS/证书名（见 §2），否则会 connection refused。
pve-ci login --server https://127.0.0.1:8165 --cacert /etc/pve-ci/server.crt --name admin
pve-ci project create --id hello-win --name hello-win
pve-ci cluster add --id c1 --node pve-node-a
pve-ci config publish --project hello-win --file examples/hello-win/ci.json
tar -C examples/hello-win -cf /tmp/src.tar .
pve-ci snapshot upload --project hello-win --file /tmp/src.tar
pve-ci run submit --project hello-win --tar-sha <sha> --config-sha <sha> --force
pve-ci run wait --run-id <id> --timeout 15m

# 查看（server 模式）：列 run、看单个 run；只读 Web UI 在 https://<host>:8165/（登录页 /login）
pve-ci run list --project hello-win
pve-ci run get --run-id <id>
```

`config.example.json` 里的 `node` 是运行期 pvetransport 实际使用的节点名，集群记录应与它保持一致。
恢复演练中 `HEALTH_HOST` 保留证书的主机名，`curl --resolve` 只把该名字指向 `HEALTH_CONNECT_IP`，这样既能连接指定地址，又继续校验证书主机名。

### 4.1 LXC 上的告警与失败可见性

- `pve-ci.service` 失败会触发 `pve-ci-alert@pve-ci.service`（备份失败触发 `pve-ci-alert@pve-ci-backup.service`），该 oneshot 把失败单元名和 `journalctl -u %i.service` 排查入口写入 journal。
- `systemctl stop pve-ci.service` 会等正在跑的 run 收尾（`--stop-grace`，默认 5 分钟）。收尾超时后进程以退出码 20 退出，systemd 把单元记为 failed 并触发上面那条告警——这是故意的：teardown 可能没做完、VM 可能留在宿主上，需要人看一眼。正常收尾完成时退出码是 0，单元是干净的 inactive。
- run 失败的 verdict 可用 `pve-ci run wait --run-id <id>` 查看，归档步骤日志用 `pve-ci run logs --run-id <id> --step <step-id>`，Web UI 根路径 `/` 也显示 run 状态与 verdict。
- 磁盘水位等系统级告警目前只落 journal。要接邮件、IM 或值班系统，需要自行部署 journal 日志采集和外部投递。
- LXC 默认没有告警投递通道。`deploy/scheduler/watch-alerts.sh` 面向 v1 本地模式，扫描 state dir 下的 `alerts/` 文件，默认不安装到 LXC；需要外部通道时自行配置 `PVE_CI_ALERT_CMD`（例如 `curl -fsS -X POST -H 'Content-Type: application/json' --data-binary @- https://ops.example.test/alert`）；
投递命令的 stdin 是告警 JSON 内容，不读 stdin 的命令会投出空正文却仍记成 delivered。脚本只清理已投递成功的告警文件（`PVE_CI_ALERT_RETAIN_COUNT` 默认 200 个、`PVE_CI_ALERT_RETAIN_DAYS` 默认 14 天），未投递的会一直保留待重试。两个上限最小按 1 处理：`0` 会一次清空已投递告警，现场全丢，脚本按 1 处理。文件名带换行的告警文件会被跳过（`.delivered` 按行记录，无法表示这种名字），并在 stderr 提示。

## 5. 备份与恢复

- 备份落点必须在独立卷/远端：`pve-ci-backup.timer` 每天 03:30 触发 `backup.service`；
  服务失败由 `OnFailure=pve-ci-alert@pve-ci-backup.service` 记入 journal（`OnFailure=` 必须写在
  `[Unit]` 段——systemd 忽略其他段里的这个键）。
- 独立卷的 LXC 做法：在 PVE 宿主上给 CT 挂一个宿主目录作 mp（备份随宿主存储走，
  与 CT rootfs 分离），例如
  `pct set <ctid> -mp0 <pve-data-mount>/<ctid>-backup,mp=/var/backups/pve-ci`；
  单机无独立存储时至少落到宿主文件系统，不要留在 CT 根卷里。
- 备份集布局：每次备份生成一个时间戳目录 `/var/backups/pve-ci/sets/<stamp>/`，内含
  `ci.db`（`sqlite3 .backup` 一致性备份）与 `state/`（状态目录镜像，排除 work/logs/rolling db），
  **DB 与 state 永远同处一个备份集**；目录 0700、文件 0600。成功后按
  `PVE_CI_BACKUP_RETAIN_DAYS`（默认 30）清理旧备份集。
- 时点语义：先取 DB、再镜像文件，两次操作之间不是原子的。DB 是权威视图，文件镜像只会比 DB 新
  （多出的归档/账本记录是无引用残留，GC 会收）；因此恢复后的 DB 不会引用"文件镜像里不存在"的归档。
- v1 账本的链尾锚点 `<stateDir>/ledger.jsonl.head` 不进备份集（与账本不是同一时点读取，
  恢复后会得到"锚点超前"而打不开账本）；恢复后锚点缺失是良性的，下次写入自动重建。
  若旧备份集已经带进了锚点、恢复后账本报 `head anchor is ahead of the file`：删除
  `<stateDir>/ledger.jsonl.head` 即可（等价于无锚点模式，下次写入重建）。
- 备份集除状态目录外还收录（存在且可读时）`/etc/pve-ci/`（配置、TLS 证书/私钥、backup.env、
  `known_hosts`）：恢复时缺这些会起不来或首次连 PVE 因陌生主机键失败。它们与备份同样敏感
  （含私钥），备份集的访问控制按最高密级处理。恢复演练只在 `/etc/pve-ci` 不存在（全新容器）
  时自动复位它；已存在的机器不覆盖，人工比对备份集 `state/etc-pve-ci/` 后自行安装。
- 加密：备份侧只需要**公钥收件人**；把 `PVE_CI_BACKUP_AGE_RECIPIENT=age1...` 写进 `/etc/pve-ci/backup.env`（0600，属主 pve-ci），
  `pve-ci-backup.service` 通过 `EnvironmentFile` 读取；加密模式备份集里只有 `backup.tar.gz.age`。
  收件人已配置但 `age` 未安装时备份直接失败，不会静默退回明文。
- **age 私钥只放恢复侧**：控制器上不放私钥，只放收件人；需要解密恢复时才把私钥带到恢复机上（0600、属主 root）：

  ```sh
  install -d -m 0700 /root/keys
  age-keygen -o /root/keys/pve-ci-backup.age   # 已有同名文件时先移走，age-keygen 不覆盖
  chmod 0600 /root/keys/pve-ci-backup.age
  age-keygen -y /root/keys/pve-ci-backup.age   # 输出的 age1... 就是 PVE_CI_BACKUP_AGE_RECIPIENT
  ```

  私钥不要放进备份集、也不要长期留在控制器上；丢了就只能换备份源恢复。
  演练脚本默认读 `/root/keys/pve-ci-backup.age`（可用 `AGE_KEY=` 覆盖），文件缺失或不可读时直接中止，
  不会拿着没解开的集合继续往下走。
- 非 root 的 bind mount：`/var/backups/pve-ci` 由 pve-ci 账户写入（unprivileged LXC 下 UID 映射不同），
  先确认 `sudo -u pve-ci test -w /var/backups/pve-ci`，否则脚本会以 “not writable” 失败；
  必要时 `chown -R <container-root-mapped-uid>:<gid> <pve-data-mount>/<ctid>-backup`。
- 恢复演练（在隔离 LXC 上以 root 执行；**只从同一个备份集取 DB 与 state**）：恢复是破坏性操作，先在隔离 LXC 演练。
  下面这段脚本 **先验证再停服务**：解密、完整性、迁移校验都在临时目录（`/var/lib/.pve-ci-restore.*`，
  与 `/var/lib/pve-ci` 同文件系统，切换是原子 rename）完成，任何一步失败线上服务仍在跑、
  `/var/lib/pve-ci` 一个字节都不动；校验通过后才 `systemctl stop`（停服务失败即中止）。
  切换前先确认 `PREV_DIR`（`/var/lib/pve-ci.pre-restore-<UTC时间>-<pid>`）不存在，**存在即中止且此时服务仍在跑**
  （`mv` 到已存在目录会变成嵌套；上一轮演练遗留的 `pve-ci.pre-restore-*` / `pve-ci.failed-restore-*` /
  `.pve-ci-restore.*` 不会被自动清理，也不会与本次重名，演练前手工确认清理）。
  旧现场整体移到 `PREV_DIR` 保留（确认新实例健康后再手工删除，不自动删）；切换后以 `/readyz` 轮询确认新实例真正就绪
  （`systemctl start` 对 `Type=simple` 只代表进程拉起），**总等待上限由脚本顶部 `READY_TIMEOUT` 控制（默认 60 秒）**。
  切换后的 chown、启动或就绪失败自动回滚：**先 `systemctl stop pve-ci.service` 停掉仍在运行的新实例**
  （stop 失败即中止回滚并保留现场，不在进程仍持有状态目录时挪目录），再把新目录挪到
  `/var/lib/pve-ci.failed-restore-<UTC时间>-<pid>` 留证、旧现场复位、重新 `systemctl start` 并做同样的就绪探测；
  回滚后仍不就绪会打印 ROLLBACK INCOMPLETE 与人工处置步骤并以非零退出。
  全新容器（没有 `/var/lib/pve-ci`）同样可用：直接放入新状态目录。
  演练期间 `/var/lib` 需要同时容纳旧现场与新现场（约 2 倍状态目录空间）；空间不足会在校验阶段失败，此时服务仍在跑。
  健康探针的协议、主机名、端口、连接地址和 CA 证书都是脚本顶部的可覆盖变量（`HEALTH_SCHEME` / `HEALTH_HOST` /
  `HEALTH_PORT` / `HEALTH_CONNECT_IP` / `HEALTH_CACERT`），默认对应 `/etc/pve-ci/default.json` 的
  `addr`（`127.0.0.1:8165`）、`tlsCert`（`/etc/pve-ci/server.crt`）和 `tls.sh` 生成的证书 CN（`hostname -f`）。
  实例改了 `addr` 的端口、证书换了路径或 CN 不是 `hostname -f` 时，**必须**用对应变量覆盖后再演练，
  否则探针目标与实际监听不一致会误判不就绪并触发回滚；不就绪时脚本会打印实际探测的 URL、连接地址与 CA 路径。
  演练依赖 `curl`（就绪探针）、`sqlite3`（完整性校验）、`rsync`（状态目录同步），
  加密备份集另需 `age`；最小化 Debian 模板通常自带 sqlite3/rsync，但常常没有 curl，
  演练前先确认（`command -v curl sqlite3 rsync`），缺 curl 时执行 `apt-get install -y curl`。

```sh
#!/bin/bash
# 写成文件后用 bash 执行（整段粘进交互式 root shell 时 set -e/trap 会接管你的会话）。
# 用法：bash restore-drill.sh <备份集目录>
# 在隔离 LXC 上以 root 运行；脚本顶部的 HEALTH_* / READY_TIMEOUT / AGE_KEY 可在环境里覆盖。
set -euo pipefail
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
# 演练还要 sqlite3（完整性校验）和 rsync（状态目录同步）：缺任一都要在动手前说清楚，
# 别把"命令不存在"当成"校验失败/同步失败"。
for bin in sqlite3 rsync; do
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
#    与备份时记录的 hmacFingerprint 人工核对（密钥必须来自同一个备份集）。
#    以上全部只读备份集、只写临时目录（唯一的例外见下方：/etc/pve-ci 不存在时在校验通过后
#    才从备份集复位）；校验失败时线上服务仍在跑、/var/lib/pve-ci 与 /etc/pve-ci 未动。
sudo -u pve-ci PVE_CI_STATE_DIR="$tmp/new" pve-ci server migrate || { echo "restore: migrate check failed" >&2; exit 1; }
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
```

## 6. 升级与回滚

1. 停服务前先确认没有运行中的 run（`pve-ci run wait` / `status`）。
2. 升级顺序：停服务 → 打 LXC 快照 → 新版本二进制 + `server migrate` → 启动。
   `server migrate` 是版本化迁移（幂等）：`schema_version` 记录已应用到哪一版，只执行
   落后版本的步骤，每条步骤连同版本号在同一事务提交；迁移文件只追加、按 expand 兼容
   变更写，已发布的步骤不再修改。启动只校验版本，不做隐式迁移：落后提示先跑 migrate，
   超前（库比二进制新）直接拒绝启动。
3. 回滚：本次升级若没跑新的结构迁移，换回上一版二进制即可。一旦 `server migrate` 抬高了
   schema 版本，旧二进制会因「库版本比本二进制新」拒绝启动——此时回滚必须先用第 2 步的
   LXC 快照（或 §4 的恢复流程）把数据库恢复到升级前，再换回上一版二进制。
4. macOS 上的 v1 launchd/scheduler 仅服务旧 CLI 流程，与 LXC server 无关；
   两者不要共用状态目录。

## 7. 安全边界

- `pve-ci-host` wrapper + sudoers `env_keep SSH_ORIGINAL_COMMAND`；客户端不得绕过 CLI 直接 ssh/qm/pvesh。
- 构建机 `lan` 模式下防火墙按 `deploy/pve-host` 说明放行；共享网络上残余风险见 SECURITY。
- 密钥 `<stateDir>/reap-hmac.key` 0600、属主 pve-ci；`server migrate` 会打印指纹，备份对账用。

## 8. 卸载与凭据处置

```sh
systemctl disable --now pve-ci.service pve-ci-backup.timer
rm -f /etc/systemd/system/pve-ci.service /etc/systemd/system/pve-ci-backup.service \
      /etc/systemd/system/pve-ci-backup.timer /etc/systemd/system/pve-ci-alert@.service
systemctl daemon-reload
rm -rf /usr/local/lib/pve-ci
rm -f /usr/local/bin/pve-ci
```

- 状态目录 `/var/lib/pve-ci`（含 `ci.db`、归档、`reap-hmac.key`）、`/etc/pve-ci`（配置、TLS 私钥/证书、
  `known_hosts`、`backup.env`）与备份集**都不是卸载的一部分**：确认不再需要后手工删除，
  或先按 §5 留一份备份归档。删除 `/etc/pve-ci` 前确认里面没有别的东西。
- `pve-ci` 系统账户：`userdel pve-ci`（先确认没有残留进程/定时任务）；它的 home 就是状态目录。
- 凭据去留：PVE 侧的 pve-ci API token（`deploy/pve-host/`）、宿主 sudoers 条目、宿主
  `authorized_keys` 里的 pve-ci 公钥、构建机 SSH key、`/etc/pve-ci/backup.env` 的 age 收件人、
  age 私钥——按各自文档撤销/删除；age 私钥只影响旧备份能否解密，若备份集还留着就先别删。
- LXC 本身若不再用于 pve-ci，按 PVE 常规流程销毁；销毁前确认备份集已迁出或不再需要。
