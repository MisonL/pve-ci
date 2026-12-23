# 可选适配器：Orca automations

核心不依赖 Orca（见设计 §14 调度器：cron/launchd/CI 系统仍可直接调用）。若所在环境使用 Orca，可用其 automations 实现夜间调度与投递；
以下为参考实现（原方案），语义承诺以原生 cron/launchd 文档为准。
触发日必须与原生调度一致：cron 的 0=周日，`0-4` 即「周日到周四夜里」，与
`deploy/scheduler/crontab.example`、launchd 模板里的 Weekday 0-4 同义；写成 `2-6`
会少跑周日与周一、多跑周六，看起来「偶尔没跑」而没人查得出原因。

```
orca automations create --name "pve-ci 夜间回归" \
  --trigger "30 2 * * 0-4" --timezone Asia/Shanghai \
  --provider claude --workspace-mode new-per-run --repo <pve-ci 仓库选择器> --setup run \
  --missed-run-grace-minutes 120 \
  --precheck "pve-ci precheck-wrapper --json" --precheck-timeout 180 \
  --prompt "只运行 caffeinate -dimsu pve-ci run --json；原样回传 verdict JSON 与 runId；不要调用 logs、不要修改 ci.json/旗标/ledger；exit!=0 时按 verdict.failureClass 复述并给出 nextAction。"
```

- skipped_precheck 的投递由 Orca 侧 watcher 完成；原生等价物是 `deploy/scheduler/watch-alerts.sh`。
- `--missed-run-grace-minutes` 等补跑语义属适配层，未经实测的承诺不写入核心。
