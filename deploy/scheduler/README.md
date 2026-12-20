# 调度资产

这些脚本/模板把 pve-ci 接到 cron 或 launchd 上，调度器中立（不依赖 Orca 等具体平台）。

| 文件 | 用途 |
| --- | --- |
| `crontab.example` | cron 示例：nightly / hourly reap / 告警投递 |
| `nightly.sh` | 夜间回归：`precheck-wrapper` 通过才 `run`；失败只落 alert |
| `reap.sh` | 周期回收：带 `PVE_CI_SCHEDULER_ROLE=scheduler` 调 `reap --execute`，负责 ssh-agent 引导 |
| `ssh-agent.sh` | 调度任务的无 tty ssh-agent 引导（支持 `PVE_CI_SSH_PASSPHRASE_FILE`） |
| `watch-alerts.sh` | 扫 state dir 下 `alerts/*.json` 并投递（投递命令从 stdin 读内容） |
| `dev.pve-ci-nightly.plist.tmpl` | launchd nightly 模板（占位符见下） |
| `dev.pve-ci-reap.plist.tmpl` | launchd reap 模板 |
| `render-plist.sh` | 渲染模板：把 `__NAME__` 占位符替换为同名环境变量，缺任何一个直接失败 |

## launchd 模板的占位符

两个模板都用 `__NAME__` 占位符，由 `render-plist.sh` 渲染：

- nightly：`__NIGHTLY_SH__`、`__PVE_CI_BIN__`、`__CI_FILE__`、`__PROJECT_DIR__`、`__PATH__`、`__HOME__`、
  `__SSH_KEY__`、`__SSH_PASSPHRASE_FILE__`
- reap：`__REAP_SH__`、`__PVE_CI_BIN__`、`__PATH__`、`__SSH_KEY__`、`__SSH_PASSPHRASE_FILE__`、`__HOME__`

环境变量名与占位符一字不差（含双下划线），例如 `__CI_FILE__=/path/ci.json`。

`PATH` 要含 preflight 依赖（go、go-winres 等），请用登录 shell 的 `$PATH` 渲染。launchd 不会替
`StandardOutPath` 建目录，安装前先：

```sh
mkdir -p ~/.local/state/pve-ci ~/Library/LaunchAgents
```

示例（渲染 nightly）：

```sh
__NIGHTLY_SH__="$PWD/deploy/scheduler/nightly.sh" \
__PVE_CI_BIN__="$PWD/pve-ci" \
__CI_FILE__="$HOME/project/ci.json" \
__PROJECT_DIR__="$HOME/project" \
__PATH__="$PATH" \
__HOME__="$HOME" \
__SSH_KEY__="$HOME/.ssh/id_ed25519" \
__SSH_PASSPHRASE_FILE__="$HOME/.config/pve-ci/ssh-pass" \
  deploy/scheduler/render-plist.sh deploy/scheduler/dev.pve-ci-nightly.plist.tmpl \
  > ~/Library/LaunchAgents/dev.pve-ci.nightly.plist
launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/dev.pve-ci.nightly.plist
```

`supervisor` 的 plist 由 `pve-ci supervisor install` 生成（会一并创建 state 目录与日志目录）。
