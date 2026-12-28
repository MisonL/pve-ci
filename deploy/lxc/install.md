# pve-ci 单机部署（PVE LXC）

一期部署形态：一个 Debian 12/13 LXC（2C/2G/30G），单进程 `pve-ci server` 独占状态目录。
构建机（Windows CI）与 PVE 宿主按 `deploy/pve-host/README.md` 准备。

## 0. 前置条件

宿主侧（PVE）先按 `deploy/pve-host/README.md` 装 wrapper、sudoers 与 `authorized_keys`，并确认
`MIRROR_ROOT` 与 `config.example.json` 的 `mirrorRoot` **逐字一致**（同一绝对路径）。
示例值 `/mnt/pve/hdd`。`mirrorRoot` **必须等于** `storage.iso` 这块 dir 存储的 `path`——
`pvesm path <id>:iso/x.iso` 的结果要落在它下面（示例 storage id=`hdd` → `/mnt/pve/hdd`），
**不是**它下面的子目录。指到 tmpfs、根盘或别的卷上会绕开存储配额，也可能在重挂载后消失。
镜像日志直接写 `<mirrorRoot>/ci-log-<runID>.jsonl`（没有 `logs/` 子目录，`mirror-put` 的名字
正则也不允许 `/`）。装错一侧时宿主 wrapper 会拒绝镜像/ISO 写入（`resolved path outside mirror root`）：
run 本身不会因此失败（`mirrorEvidence` 只追加 `log_mirror` 事件），但证据镜像会静默缺失——启动探针会在
`server.log` 与审计里报出一次镜像不可用，日常要靠 `pve-ci run events` 里的 `log_mirror` 发现。

各侧需要预建的目录（不存在时 wrapper 与备份都以"目录不存在"失败，不会自动创建）：

| 位置 | 路径 | 属主/权限 |
| --- | --- | --- |
| 控制器 LXC | `/var/lib/pve-ci`、`/etc/pve-ci`、`/var/backups/pve-ci` | `pve-ci:pve-ci 0700`（见 §1） |
| 控制器 LXC | `/usr/local/lib/pve-ci` | `root:root 0755`（见 §1） |
| PVE 宿主 | `<mirrorRoot>`（= `storage.iso` 的 dir 存储 path） | 由存储插件建好；`pve-ci` 账号需可写 |
| PVE 宿主 | `<mirrorRoot>/template/iso` | 由存储插件建好（`pvesm path <id>:iso/x.iso` 的父目录） |
| 构建机 | `remoteRoot`（示例 `C:\ci\runs`） | `svc-ci` 可写，见 `deploy/pve-host/README.md` |

LXC 内需要的命令（最小化 Debian 模板不全有）：

| 命令 | 用途 | 安装 |
| --- | --- | --- |
| `sqlite3` | `server migrate`、备份一致性检查、恢复演练 | `apt-get install -y sqlite3` |
| `rsync` | 备份状态镜像、恢复演练 | `apt-get install -y rsync` |
| `curl` | 恢复演练就绪探针 | `apt-get install -y curl` |
| `age` | 仅加密备份集需要（`PVE_CI_BACKUP_AGE_RECIPIENT`） | `apt-get install -y age` |
| `openssh-client` | 控制器直连 PVE 宿主/构建机（注入 wrapper 与 sshd），备份与恢复本身不做远端复制 | `apt-get install -y openssh-client` |
| `iproute2` | 控制器路由 unit（`/sbin/ip route`） | 模板通常自带 `ip`；没有时 `apt-get install -y iproute2` |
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
install -m 0644 deploy/lxc/pve-ci-watch.service /etc/systemd/system/
install -m 0644 deploy/lxc/pve-ci-watch.timer /etc/systemd/system/
install -m 0644 deploy/lxc/pve-ci-nightly.service /etc/systemd/system/
install -m 0644 deploy/lxc/pve-ci-nightly.timer /etc/systemd/system/
install -m 0644 deploy/lxc/pve-ci-alert@.service /etc/systemd/system/
# 告警投递通道 + 巡检目标地址。里面不放凭据：/readyz 不需要认证。已存在时别覆盖。
# **PVE_CI_SERVER 必须与 default.json 的 addr 同址**（addr 改成管理地址后这里还写回环，
# 巡检就永远报 server_unreachable，而服务本身是好的）——地址只写在这里，单元里没有。
# 属组要给 pve-ci 读：systemd 以 root 读 EnvironmentFile，单元照样起，但 §4.1 那句
# `sudo -u pve-ci … . /etc/pve-ci/watch.env` 的手工验收会 Permission denied。
test -e /etc/pve-ci/watch.env || install -g pve-ci -m 0640 deploy/lxc/watch.env.example /etc/pve-ci/watch.env
# 夜间回归要 PAT，属于凭据文件：0600 且属主就是跑它的服务用户，已存在时别覆盖。
test -e /etc/pve-ci/nightly.env || install -o pve-ci -g pve-ci -m 0600 deploy/lxc/nightly.env.example /etc/pve-ci/nightly.env
install -m 0755 deploy/lxc/backup.sh deploy/lxc/tls.sh deploy/lxc/restore-drill.sh deploy/lxc/nightly.sh /usr/local/lib/pve-ci/
```

`pve-ci --version` 打印 `VERSION (contract N, commit <7位 vcs.revision>)`（无 vcs 信息时省略 commit）；
`make build` 会注入 `VERSION` 文件的版本号，直接 `go build` 得到的是 `dev`。核对线上二进制与仓库提交：
`go version -m /usr/local/bin/pve-ci | grep vcs.revision` 对照 `git rev-parse HEAD`。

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
做一次连通性验证（应返回 `qm list` 输出）。上面这串按**控制器上的 root** 写（root 能读 0600 的
`/var/lib/pve-ci/id_ed25519`）；换成别的账号要加 `sudo -u pve-ci` 前缀。

`build.windowsCI` 也可以各用一份专用文件、与宿主分开轮换：`identityFile` 指 `/var/lib/pve-ci/id_ed25519_build`
（单独 `ssh-keygen -f` 生成，公钥装构建机 `svc-ci` 的 `authorized_keys`）、`knownHosts` 指
`/etc/pve-ci/known_hosts_build`（只 `ssh-keyscan -p <build.windowsCI.port> -t ed25519 <build-host>`）。
两者都在 `/etc/pve-ci/` 与 `/var/lib/pve-ci` 下，随状态目录与 `/etc/pve-ci` 一起进备份集、恢复后即可连。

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
systemctl enable --now pve-ci-watch.timer    # 每 5 分钟巡检 readyz 与备份集新鲜度（见 §4.1）
systemctl enable --now pve-ci-nightly.timer  # 每天 02:30（容器时区，见 §4.2）跑一次真实回归；不想占车道就别 enable
# 03:30 按容器本地时区（Debian 容器默认 UTC，即北京时间 11:30）；需要别的时区先设容器时区。

# 装完手跑一次巡检，确认目标地址/证书路径对得上（异常时退出码 20，输出是一份 JSON）：
systemctl start pve-ci-watch.service && journalctl -u pve-ci-watch.service -n 20 --no-pager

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
`pve-ci server` 的 `--cluster`（默认 `default`）决定本实例认领哪个集群的 run 队列：`pve-ci.service` 已带 `--cluster c1`，所以 `cluster add` 的 `--id` 也必须是 `c1`——两边不一致时提交的 run 会留在别的集群队列里永远不被认领。

`backupWindow` **不是** pve-ci 自己的备份计划，别和 `pve-ci-backup.timer` 混读：它是**宿主机 vzdump
的窗口**，`pve-ci preflight` 用它来判断「现在正撞上主机全盘备份，跑 CI 会抢 IO」，落在窗口内就把
run 判为不就绪。pve-ci 的状态备份由 systemd timer 决定（见下面「备份」一节），两者时间可以重叠，
但语义完全不同。填写方法：查 `pvesh get /cluster/backup/jobs` 里各任务的 `schedule`，把它们的
时间段列进来（逗号分隔）；没有 vzdump 任务就留空（留空 = 不限制）。示例配置里留空就是
这个意思——别照抄一个跟宿主 vzdump 无关的时间段。这个字段只被 v1 CLI 的 `pve-ci preflight` 读取，
v3 server 模式不会自动跑 preflight，所以它不会拦你的 run。
恢复演练中 `HEALTH_HOST` 保留证书的主机名，`curl --resolve` 只把该名字指向 `HEALTH_CONNECT_IP`，这样既能连接指定地址，又继续校验证书主机名。

### 4.1 LXC 上的告警与失败可见性

- `pve-ci.service` 失败会触发 `pve-ci-alert@pve-ci.service`（备份失败触发 `pve-ci-alert@pve-ci-backup.service`），该 oneshot 把失败单元名和 `journalctl -u %i.service` 排查入口写入 journal。
- `systemctl stop pve-ci.service` 会等正在跑的 run 收尾（`--stop-grace`，默认 5 分钟）。收尾超时后进程以退出码 20 退出，systemd 把单元记为 failed 并触发上面那条告警——这是故意的：teardown 可能没做完、VM 可能留在宿主上，需要人看一眼。正常收尾完成时退出码是 0，单元是干净的 inactive。
- run 失败的 verdict 可用 `pve-ci run wait --run-id <id>` 查看，归档步骤日志用 `pve-ci run logs --run-id <id> --step <step-id>`，Web UI 根路径 `/` 也显示 run 状态与 verdict。
- server 模式的就绪探针是 `GET /readyz`（200 且 `{"degraded":false,"status":"ready"}`），或 `pve-ci info`。别拿 `pve-ci status --json` 判断 server 就绪——那是 v1 本地账本动词，读的是当前用户自己的本地账本（若残留空 ledger 会返回 `{"runs":[]}` 且 exit 0），和 server 队列无关；0.1.4 起它在 server 部署下直接 exit 30 并指向 `run list`（工作站上存过会话也算 server 部署），控制器上以 root 跑同样被拒。
- server 模式的告警生产者是 `pve-ci-watch.timer`（每 5 分钟跑 `pve-ci watch`）：它查 `GET /readyz` 的
  `degraded`/`status`，并检查 `/var/backups/pve-ci/sets/` 里最新备份集的年龄（默认上限 26h，所以备份连续
  失败会在下一个窗口后被报出来；当晚备份**进程失败**由 `OnFailure=pve-ci-alert@pve-ci-backup.service` 立刻记）。
  任一项不合格就以退出码 20 结束——单元进 journal 并触发 `pve-ci-alert@pve-ci-watch.service`，同时把
  一条 JSON 投递给 `PVE_CI_ALERT_CMD`（若有）。投递去重由状态文件记：故障持续期间默认每 6h 再投一次
  （`--repeat`），恢复后状态翻回 `ok`，下一次故障会立刻再投。契约号不一致只记 `warn`、不影响退出码，
  因为升级期客户端与服务端不同代是正常状态。地址与 CA 一律来自 `/etc/pve-ci/watch.env`
  （`PVE_CI_SERVER`/`PVE_CI_CACERT`），单元里没有地址字面量——`addr` 绑管理地址时写回环会永远误报。
  手工跑一次：`systemctl start pve-ci-watch.service`，或直接
  `sudo -u pve-ci sh -c 'set -a; . /etc/pve-ci/watch.env; set +a; pve-ci watch'`。
- 磁盘水位等系统级告警目前只落 journal。要接邮件、IM 或值班系统，需要自行部署 journal 日志采集和外部投递。
- LXC 默认没有外部投递通道，要自己配 `/etc/pve-ci/watch.env`（`deploy/lxc/watch.env.example`）。
  推荐用内置动词投（**`alert-send` 从 v0.1.3 起才有**：控制器上的 CLI 没升到本版之前，
  这条命令会以「未知动词」失败，投递等于没配）：
  `PVE_CI_ALERT_CMD=/usr/local/bin/pve-ci alert-send --format wecom`，
  并把目标 URL 单独放 `PVE_CI_ALERT_URL_FILE=/etc/pve-ci/alert-webhook.url`——**别把带 key 的 URL
  写进 `PVE_CI_ALERT_CMD`**：那条命令按 argv 直接 exec，URL 会进 `ps` 与 journal，而 watch 本来就把
  投递失败的原文写进日志。建这个文件（含凭据，0600 且属主是服务用户）：

  ```sh
  printf '%s\n' 'https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=<KEY>' >/etc/pve-ci/alert-webhook.url
  chown pve-ci:pve-ci /etc/pve-ci/alert-webhook.url && chmod 0600 /etc/pve-ci/alert-webhook.url
  ```

  `alert-send` 认通道 body 里的 `errcode`：企微这类通道 HTTP 200 但 key 已失效时，它按失败退出 20，
  不会让 watch 把去重时间翻过去、把这条故障静音。出站正文会过一遍本 CLI 的脱敏出口，所以 IM 里看到的
  是 `[REDACTED-IP]` 而不是控制器地址——结论码与坏在哪一项都保留。演练一条（不需要等真故障）：

  ```sh
  sudo -u pve-ci sh -c 'printf %s "{\"ok\":false,\"summary\":\"alert-send 演练\",\"findings\":[{\"code\":\"selftest\",\"level\":\"fail\",\"detail\":\"这条是部署演练\"}]}" \
    | pve-ci alert-send --url-file /etc/pve-ci/alert-webhook.url --format wecom'
  ```

  期望输出 `alert-send: delivered` 并且群里真出现那条消息；只看到 delivered 而群里没有，就是通道侧
  被吞了，按报错里的 scheme://host 查。
  `deploy/scheduler/watch-alerts.sh` 面向 v1 本地模式，扫描 state dir 下的 `alerts/` 文件，默认不安装到 LXC；两条路共用同一个约定：**投递命令从 stdin 读告警 JSON**。
投递命令的 stdin 是告警 JSON 内容，不读 stdin 的命令会投出空正文却仍记成 delivered。脚本只清理已投递成功的告警文件（`PVE_CI_ALERT_RETAIN_COUNT` 默认 200 个、`PVE_CI_ALERT_RETAIN_DAYS` 默认 14 天），未投递的会一直保留待重试。两个上限最小按 1 处理：`0` 会一次清空已投递告警，现场全丢，脚本按 1 处理。文件名带换行的告警文件会被跳过（`.delivered` 按行记录，无法表示这种名字），并在 stderr 提示。
- 没配 `PVE_CI_ALERT_CMD` 时 `pve-ci watch` 默认**不算**故障（findings 为空 = 健康，这个读法不能被"没通道"污染）。
  但"装好了、通道没配、真出事那天什么都出不了这台机器"必须是部署验收能挡住的：验收那一次带上
  `--require-channel`，它会在缺通道时以退出码 20 报 `alert_channel_missing`。日常 timer 跑的单元里不带这个旗标。
  验收命令：`sudo -u pve-ci sh -c 'set -a; . /etc/pve-ci/watch.env; set +a; pve-ci watch --require-channel'`。

### 4.2 夜间回归（pve-ci-nightly.timer）

`pve-ci watch` 只看服务是否活着，看不出流水线是否还跑得通——真装 VM、真跑断言的那一趟得有人定时触发。
一期不带内置调度器，`deploy/lxc/nightly.sh` 就是第一方那份 timer 驱动脚本，走的全是公开 CLI 动词。
装完先手跑一次（`systemctl start pve-ci-nightly.service`，再看 `journalctl -u pve-ci-nightly.service -n 30`），
确认 env 里的项目、路径与 PAT 都对得上，再让 timer 接管。

- 流程：打源码 tar → `snapshot upload` → `config list` 取当前生效的 `configSha` → `run submit` →
  `run wait`。退出码就是 verdict（0 通过 / 20 失败 / 30 用法或前置错误），单元失败由
  `OnFailure=pve-ci-alert@pve-ci-nightly.service` 记进 journal。
- 配置全在 `/etc/pve-ci/nightly.env`（`deploy/lxc/nightly.env.example`）：项目 id、控制器上可读的
  **项目目录**（不是仓库根，tar 根必须是被测项目目录）、`PVE_CI_SERVER`/`PVE_CI_CACERT`，
  以及 `PVE_CI_TOKEN`——**放 runner PAT，不要放管理员凭据**，文件保持 0600。
  PAT 由管理员签发：`pve-ci token create --project <id> --role runner --out <文件>`，明文只落进那个
  0600 文件、stdout 只回 id；把其中的 `PVE_CI_TOKEN` 值抄进 nightly.env 后删掉临时文件。
  归因要有预期：PAT 记的是**铸它的那个账号**（`token create` 没有 `--user`，见 `docs/usage.md` §2.3），
  所以夜间 run 的 `actor` 会是管理员。想让夜间回归单独归因，就得给夜间任务单独建账号并改走会话凭据。
- 幂等键是 `nightly-<git sha>`（源码目录不是 git 仓库时退回 `nightly-<日期>`）：同一提交被重复触发会
  收敛到同一个 run，不会再建一台 VM。服务端的结果缓存（按 tar + config 内容）也在这层兜一道。
- 车道是串行的（`maxParallel=1`），这一趟会独占整条队列到它跑完，别的 agent run 排在后面等
  `queueDeadline`（默认 30 分钟）。**`OnCalendar=02:30` 按容器本地时区解释**：Debian 容器默认 UTC，
  所以这一趟实际落在北京 10:30——对以北京作息为主的团队，这是上午高峰而不是低峰。要挪到本地凌晨，
  改 `OnCalendar`（例如 `18:30:00` = 北京 02:30，或直接在表达式尾部写时区 `*-*-* 02:30:00 Asia/Shanghai`——
  systemd 的 NEWS 记 235 起支持带时区的日历表达式，能不能用要以 `systemd-analyze calendar '<表达式>'`
  解析得出来准；两种改法都再跑一次 `systemd-analyze verify pve-ci-nightly.timer` 确认 unit 没写错）或给容器设
  时区，别照抄这里的默认值。**这几种改法是「任选一种」，不能叠**：把容器时区设成 `Asia/Shanghai` 之后，
  `OnCalendar=18:30:00` 表示的是北京 18:30（=10:30Z）而不是 02:30；改完一律用
  `systemctl daemon-reload && systemctl list-timers pve-ci-nightly.timer` 看 NEXT 落在你要的那一刻再收工。
  当天有人依赖
  这条 lane 时，`systemctl stop pve-ci-nightly.timer` 比给提交加 `--force` 更合适。
- 脚本里没有 `--force`，也没有 `--ci-file`：夜间回归要的就是"和 agent 提交完全同一条路"，
  任何绕过结果缓存或自定义断言的旗标都会让它测不到真实链路。

## 5. 备份与恢复

- 备份落点必须在独立卷/远端：`pve-ci-backup.timer` 每天 03:30 触发 `backup.service`
  （这一行说的是**本项目的状态备份**；配置里的 `backupWindow` 是宿主 vzdump 窗口，与它无关）；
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
  `pve-ci-backup.service` 通过 `EnvironmentFile` 读取；加密模式备份集里是 `backup.tar.gz.age` 与
  `hmacFingerprint`（两者都 0600）。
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
  `HEALTH_PORT` / `HEALTH_CONNECT_IP` / `HEALTH_CACERT`）。默认值对应示例配置 `config.example.json` 的
  `addr`：`127.0.0.1:8165`（`tlsCert` 为 `/etc/pve-ci/server.crt`，证书 CN 为 `hostname -f`）。
  **只要 `default.json` 的 `addr` 不是 `127.0.0.1:8165`（例如监听固定地址 `192.0.2.10:8165`），就必须设
  `HEALTH_CONNECT_IP=<addr 的 IP 部分>`（如 `HEALTH_CONNECT_IP=192.0.2.10`）**，端口不是 8165 时同时设
  `HEALTH_PORT`；证书换了路径或 CN 不是 `hostname -f` 也须覆盖对应变量。否则探针目标与实际监听不一致会误判
  不就绪并触发回滚；不就绪时脚本会打印实际探测的 URL、连接地址与 CA 路径。
  演练依赖 `curl`（就绪探针）、`sqlite3`（完整性校验）、`rsync`（状态目录同步）与 `sudo`（以 pve-ci 身份跑
  migrate 校验），加密备份集另需 `age`；最小化 Debian 模板通常自带 sqlite3/rsync，但常常没有 curl 与 sudo，
  演练前先确认（`command -v curl sqlite3 rsync sudo`），缺哪个装哪个（`apt-get install -y curl sudo`）。

脚本正文不在这里：`deploy/lxc/restore-drill.sh`（唯一出处，契约由
`internal/config/deploy_test.go` 固定）。把它拷进隔离 LXC 后用 root 执行：

```sh
sudo bash restore-drill.sh /var/backups/pve-ci/sets/<UTC时间戳>
# 加密集需要身份：AGE_KEY=/root/keys/pve-ci-backup.age sudo -E bash restore-drill.sh <集>
```

注意：脚本默认 umask 077（解出来的是 TLS 私钥与 HMAC 密钥，不能落盘成 0644），
解密出的明文整包 tar 在解包后立即删除；临时目录用 `chmod 711` 而不是 700 ——
其中的 `pve-ci server migrate` 要以 `sudo -u pve-ci`  traverse 进去读状态，
700 会让演练在迁移校验那一步假失败。

## 6. 升级与回滚

1. 升级前排空：`pve-ci run list --project <id>` 看到没有 `running`/`queued` 的 run 再动手
   （`status` 是 v1 本地流程的动词，server 模式不适用；`capacity` 是 server 模式动词；`stop-grace` 收尾语义见 §4.1）。
2. 升级顺序：停服务 → 打 LXC 快照 → 新版本二进制 + `server migrate` → 启动。
   - 打快照在 PVE 宿主上做：`pct snapshot <ctid> pre-upgrade-<版本>`（时间点前的整机状态，含状态目录与 `/etc/pve-ci`）；
     若 LXC 没有可快照的存储，退化为
     `(umask 077; tar -C / -cf /var/backups/pve-ci/ci-premigrate-<UTC>.tar var/lib/pve-ci etc/pve-ci)`
     （状态目录与 `/etc/pve-ci` 必须在同一个包里）——**`/var/backups/pve-ci/ci-premigrate-*.db` 这类裸 DB 副本不够，
     它不含 TLS 私钥与 `reap-hmac.key`，回滚后会起不来或账本对不上**。包里有这两把钥匙，所以套一层
     `umask 077`：默认 umask 022 会把 tar 落成 0644（`/var/backups/pve-ci` 本身是 0700 pve-ci，能进去的只有
     root 与 pve-ci，但这按仓里对这类产物的 0600 口径来）。
   - 旧二进制先留一份：`cp -p /usr/local/bin/pve-ci /usr/local/bin/pve-ci.prev`（回滚直接换回）。
   - `server migrate` 必须带状态目录，且以 `pve-ci` 身份跑（服务已停，离线路径持写锁）：
     `sudo -u pve-ci PVE_CI_STATE_DIR=/var/lib/pve-ci pve-ci server migrate`
     （漏了 `PVE_CI_STATE_DIR` 会去啃 `pve-ci` 用户的 `~/.local/state/pve-ci`，结果是一个空库迁移成功，
     接着启动时再报版本落后——看起来像"迁移没生效"）。
   `server migrate` 是版本化迁移（幂等）：`schema_version` 记录已应用到哪一版，只执行
   落后版本的步骤，每条步骤连同版本号在同一事务提交；迁移文件只追加、按 expand 兼容
   变更写，已发布的步骤不再修改。启动只校验版本，不做隐式迁移：落后提示先跑 migrate，
   超前（库比二进制新）直接拒绝启动。
3. 回滚：本次升级若没跑新的结构迁移，把 `pve-ci.prev` 换回 `/usr/local/bin/pve-ci` 重新启动即可。
   一旦 `server migrate` 抬高了 schema 版本，旧二进制会因「库版本比本二进制新」拒绝启动——
   此时回滚必须先恢复第 2 步的快照（或按 §5 从升级前的备份集恢复），再换回上一版二进制。
   升级只换二进制，**不会带上新的 systemd 单元**：某个版本新增的 unit（如 `pve-ci-nightly.service/.timer`
   与 `/usr/local/lib/pve-ci/nightly.sh`）要按 §2 重新 `install`、按 §4 `enable`，否则服务升了、
   新功能却静默不跑。回滚时同理：旧二进制配新单元会缺动词（如 0.1.0 的 CLI 没有 `config list`），
   所以退回上一版也要把 nightly 这类新增单元停掉。
4. macOS 上的 v1 launchd/scheduler 仅服务旧 CLI 流程，与 LXC server 无关；
   两者不要共用状态目录。

## 7. 安全边界

- `pve-ci-host` wrapper + sudoers `env_keep SSH_ORIGINAL_COMMAND`；客户端不得绕过 CLI 直接 ssh/qm/pvesh。
- 构建机防火墙与 `lan`/`nat` 模式见 `deploy/pve-host/README.md`；共享网络上的残余风险见 `SECURITY.md`。
- 密钥 `<stateDir>/reap-hmac.key` 0600、属主 pve-ci。`pve-ci server migrate` 会在 stdout 打出
  `schema=<n> stateDir=<dir> hmacFingerprint=<64 hex>`，其中指纹是 key 文件字节的 sha256
  （与 `secrets.Key.Fingerprint` 同一算法，不泄露密钥本身）——这就是对账用的数据源。
- 备份集里同时存一份 `hmacFingerprint`（backup.sh 用 `sha256sum` 现算，0600）：恢复演练把
  `migrate` 打印的值与它对账，不一致直接中止（说明恢复出的 key 不是备份时那把）；旧备份集
  缺这个文件时只告警，人工用备份集里 `state/reap-hmac.key` 的 `sha256sum` 比对。
  手工核对时也走同一套：`sha256sum <备份集>/state/reap-hmac.key` 与当前 `server migrate` 的输出比较。
- 审计脱敏是写入口径：`audit_log` 有 append-only 触发器，脱敏修复之前写入的旧行不会原地回填
  （旧行 `target` 可能仍是原始 IP）。新写入的 actor/target 已统一走归档脱敏；如确需清旧行只能
  走备份→重建表，属于受控变更。

## 8. 卸载与凭据处置

```sh
systemctl disable --now pve-ci.service pve-ci-backup.timer pve-ci-watch.timer pve-ci-nightly.timer
# route unit 只在按 §9 配测试网时才装。没装过时直接 disable 会以 exit 5 报
# "Unit pve-ci-route.service not loaded"（不影响上面四条），所以按存在性判断——
# 真装了却没停掉就照常报错：
if [ -e /etc/systemd/system/pve-ci-route.service ]; then
  systemctl disable --now pve-ci-route.service
fi
rm -f /etc/systemd/system/pve-ci.service /etc/systemd/system/pve-ci-backup.service \
      /etc/systemd/system/pve-ci-backup.timer /etc/systemd/system/pve-ci-alert@.service \
      /etc/systemd/system/pve-ci-watch.service /etc/systemd/system/pve-ci-watch.timer \
      /etc/systemd/system/pve-ci-nightly.service /etc/systemd/system/pve-ci-nightly.timer \
      /etc/systemd/system/pve-ci-route.service
systemctl daemon-reload
rm -rf /usr/local/lib/pve-ci
rm -f /usr/local/bin/pve-ci
```

- 状态目录 `/var/lib/pve-ci`（含 `ci.db`、归档、`reap-hmac.key`、去重状态 `watch.state`）、`/etc/pve-ci`（配置、TLS 私钥/证书、
  `known_hosts`、`backup.env`、`watch.env`、`nightly.env`）与备份集**都不是卸载的一部分**：确认不再需要后手工删除，
  或先按 §5 留一份备份归档。删除 `/etc/pve-ci` 前确认里面没有别的东西。
- `pve-ci` 系统账户：`userdel pve-ci`（先确认没有残留进程/定时任务）；它的 home 就是状态目录。
- 凭据去留：宿主 sudoers 条目、宿主
  `authorized_keys` 里的 pve-ci 公钥、构建机 SSH key、`/etc/pve-ci/backup.env` 的 age 收件人、
  age 私钥——按各自文档撤销/删除；age 私钥只影响旧备份能否解密，若备份集还留着就先别删。
- LXC 本身若不再用于 pve-ci，按 PVE 常规流程销毁；销毁前确认备份集已迁出或不再需要。

## 9. CI 测试网络（vmbr-ci、网关 CT、控制器与宿主路由）

一期拓扑（占位地址与 `config.example.json`、`deploy/pve-host/` 一致）：

```
控制器 LXC ── eth0 ── vmbr0 ── 网关 CT eth0 ──(NAT masquerade)── 管理网
    │                              │
    │                              └─ eth1 198.51.100.1/24
    └─ 静态路由 198.51.100.0/24       └── vmbr-ci（PVE 宿主，无上行）
       via 192.0.2.11                     └── CI 测试 VM（DHCP 198.51.100.100-200）
PVE 宿主 ── 静态路由 198.51.100.0/24 via 192.0.2.11（exposure-probe 与 ISO/镜像工具依赖）
```

- 地址：控制器 `192.0.2.10`、网关管理口 `192.0.2.11`、PVE 宿主 `192.0.2.251`、vmbr0 网关 `192.0.2.254`；
  测试网 `198.51.100.0/24`，网关测试口 `198.51.100.1`，DHCP 池 `198.51.100.100-200`（12h 租期）。
- `vmbr-ci` **无上行**（`bridge-ports none`）：测试 VM 与办公网二层隔离，出站只能经网关 CT。
  宿主在 `vmbr-ci` 上关闭 IPv6（`vmbr-ci.interfaces` 的 post-up sysctl）：否则测试 VM 可经 IPv6 link-local
  直连宿主的管理服务（sshd、pveproxy、rpcbind 等），绕过网关隔离。
- 网关 CT（unprivileged，1 vCPU / 512 MiB 足够 dnsmasq+nft）：`eth0` 接 `vmbr0` 走管理网，`eth1` 接 `vmbr-ci`。
  `99-pve-ci.conf` 在 `eth1` 上关闭 IPv6 并显式关掉 IPv6 转发（测试网只有 IPv4）。
- 转发策略：`forward` 默认 **drop**；只放行「控制器 `192.0.2.10`、PVE 宿主 `192.0.2.251` → 测试网」
  （入口 `eth0`、出口 `eth1`）以及已建立连接的回包。测试网主动出站默认被丢（一期 hello-win 无需出站；
  需要出站的项目按目的地址在网关规则里放行）。回程 NAT 在 `eth0` 上做 masquerade。
- 网关自身也不暴露给测试网：`input` 默认 **drop**，`eth0` 管理侧整面放行、`lo` 与回包放行；
  `eth1` 只放行 DHCP（udp 67，IPv4 广播）、DNS（udp/tcp 53）与 ICMP echo-request（测试 VM 探活 ping 网关），
  且 DNS/ICMP 限目标为网关测试口 `198.51.100.1`。测试网里的主机打不到网关 CT 的 sshd 等管理端口，
  ping 网关管理口也会被丢弃。
- DNS 不出测试网：dnsmasq 配 `no-resolv`，不读 `/etc/resolv.conf` 向上游转发（DNS 是网关本机进程，
  不走 `forward` 链，不加这一行就等于给测试网开了一条到管理网 DNS 的后门）；配 `no-hosts`，不把网关
  `/etc/hosts` 里的管理侧主机名解析给测试网。需要白名单解析时显式写 `server=/<domain>/<ip>`，
  并自行限定网关 `output` 链的出站（当前 `output` 为 policy accept，没有内置规则可同步）。
- 正向对照：`exposure-probe` 在宿主上先用 `ip route get`（必须经网关或 `dev vmbr-ci`）、
  `ping $CI_GATEWAY`（网关管理口）与 `ping <guest>` 三重预检确认路径；guest 的 `pre-checks.ps1`
  只放行 ICMPv4 echo-request 供这条 ping 使用。缺路由、网关不可达或 guest 不应答都会 exit 66 失败关闭，
  而不是把空探测输出当「端口全关」放行。
- 路由：控制器与 PVE 宿主各装一份 `pve-ci-route.service`（同一内容，`ip` 路径按宿主 `/usr/sbin/ip`、
  控制器 `/sbin/ip`）。宿主到测试网的路由是 `exposure-probe` 的正向对照前提：没有它，宿主发的探测包
  走默认路由进办公网、三次连接全超时，wrapper 会直接报 `no route to CI network via …`（而不是把
  空输出当「端口全关」）。

仓库资产（唯一出处，契约由 `internal/config/deploy_test.go` 固定）：

| 仓库文件 | 安装位置 | 说明 |
| --- | --- | --- |
| `deploy/network/vmbr-ci.interfaces` | PVE 宿主 `/etc/network/interfaces` 末尾 | 建 `vmbr-ci` 网桥片段（`ifup vmbr-ci` 生效；post-up 关 IPv6） |
| `deploy/network/host/pve-ci-route.service` | PVE 宿主 `/etc/systemd/system/pve-ci-route.service` | 宿主到测试网的静态路由 + `ExecStop` 清理 |
| `deploy/network/gateway/nftables.conf` | 网关 CT `/etc/nftables.conf` | `forward`/`input` 默认 drop + masquerade（eth1 仅 IPv4 67/53/ICMP，DNS/ICMP 限 198.51.100.1） |
| `deploy/network/gateway/dnsmasq-pve-ci.conf` | 网关 CT `/etc/dnsmasq.d/pve-ci.conf` | `interface=eth1` + `bind-interfaces` + `no-resolv` + `no-hosts` |
| `deploy/network/gateway/99-pve-ci.conf` | 网关 CT `/etc/sysctl.d/99-pve-ci.conf` | `net.ipv4.ip_forward=1` + eth1 关 IPv6 / 关 IPv6 转发 |
| `deploy/network/lxc/pve-ci-route.service` | 控制器 LXC `/etc/systemd/system/pve-ci-route.service` | 静态路由 oneshot + `ExecStop` |

安装顺序（每步都可单独验证）：

1. PVE 宿主：把 `vmbr-ci.interfaces` 片段追加进 `/etc/network/interfaces`，`ifup vmbr-ci`，`ip -br link show vmbr-ci`；
   装 `deploy/network/host/pve-ci-route.service` 到 `/etc/systemd/system/`，`systemctl daemon-reload && systemctl enable --now pve-ci-route.service`。
2. 建网关 CT（两网卡：`eth0` 接 `vmbr0` 静态 `192.0.2.11/23`，`eth1` 接 `vmbr-ci` 静态 `198.51.100.1/24`），
   装 `nftables`、`dnsmasq`；把三份 gateway 配置拷到对应路径；
   `sysctl --system`、`systemctl enable --now nftables dnsmasq`。
3. 控制器 LXC：装 `pve-ci-route.service`，`systemctl enable --now pve-ci-route.service`。

验证：

```sh
# 网关 CT 内
nft list chain inet filter forward                # policy drop；只放行 eth0→eth1 的 host/controller → CI 网 + 回包
nft list chain inet filter input                  # policy drop；lo/回包/eth0 整面 + eth1 仅 67(IPv4)/53/ICMP echo（DNS/ICMP 限 198.51.100.1）
sysctl net.ipv4.ip_forward                        # = 1
sysctl net.ipv6.conf.eth1.disable_ipv6            # = 1
sysctl net.ipv6.conf.all.forwarding               # = 0
ss -lunp | grep :67                               # dnsmasq DHCP 只绑在 eth1（0.0.0.0%eth1:67），不在 eth0 上
# PVE 宿主与控制器内
ip route get 198.51.100.100                       # via 192.0.2.11
# PVE 宿主内
sysctl net.ipv6.conf.vmbr-ci.disable_ipv6         # = 1
ip -6 addr show vmbr-ci                           # 无 inet6
# 从测试 VM：能拿到 198.51.100.x 租约；ping 198.51.100.1 通（ICMP echo 只放行到网关测试口）；
#             解析外网域名失败（no-resolv）、解析不到网关管理口主机名（no-hosts）；
#             访问管理网/网关管理口被丢（默认无出站；ping 网关管理口也被 daddr 限定丢弃）
```

安全注意：`dnsmasq` 的 `interface=eth1` 与 `bind-interfaces` 两个都要有——只写 `interface` 在某些
发行版上仍会监听全部地址，等于把 DHCP 暴露到管理网。`no-resolv`、`no-hosts` 与 `input` 的 `policy drop` 是
测试网隔离的补充边界（DNS 不经 forward 链；网关自身是管理网的跳板；本机 hosts 名字不泄漏）。`forward` 白名单
限定 `iifname "eth0" oifname "eth1"`（防测试网内伪造源地址），`input` 的 eth1 放行限定 IPv4/目标地址；
`forward`/`input` 的 `policy drop` 是默认拒绝的落点，新增放行规则要连同 `ct state established,related accept`
一起看，别顺手把 `policy` 改成 `accept`。宿主与网关测试口都关闭 IPv6（见上），升级内核后若出现新的 IPv6
使能路径，先查 `ip -6 addr show vmbr-ci` 与 `sysctl net.ipv6.conf.eth1.disable_ipv6`。
