// supervisor tick|install|uninstall 与 audit 命令。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/deploy"
	"github.com/MisonL/pve-ci/internal/cliexit"
	"github.com/MisonL/pve-ci/internal/clock"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/paths"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/secrets"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/supervisor"
)

func runSupervisor(args []string) int {
	if len(args) == 0 {
		eprintln("usage: pve-ci supervisor tick|install|uninstall")
		return 30
	}
	switch args[0] {
	case "tick":
		fs := flag.NewFlagSet("supervisor tick", flag.ExitOnError)
		cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
		_ = fs.Parse(args[1:])
		if rejectPositional(fs) {
			return 30
		}
		cfg, err := loadConfig(*cfgPath)
		if err != nil {
			eprintln("supervisor tick:", err)
			return cliexit.SchemaInvalid
		}
		l, err := ledger.Open(paths.LedgerPath(), nil, clock.System())
		if err != nil {
			eprintln("supervisor tick:", err)
			return 20
		}
		key, kerr := secrets.LoadOrCreateChecked(filepath.Join(paths.StateDir(), "reap-hmac.key"), paths.StateDir())
		if kerr != nil {
			eprintln("supervisor tick:", kerr)
			return 20
		}
		rep, err := supervisor.Tick(context.Background(), supervisor.Deps{
			T: pvetransport.New(cfg), L: l, Cfg: cfg,
			StateDir: paths.StateDir(), Now: time.Now, Key: key,
		})
		if err != nil {
			eprintln("supervisor tick:", err)
			return 20
		}
		// 告警同时落 durable 文件（watch-alerts.sh 投递）：launchd 会话没人盯着 stdout。
		if aerr := persistSupervisorAlerts(paths.StateDir(), rep, time.Now()); aerr != nil {
			eprintln("supervisor tick: alert file:", aerr)
			return 20
		}
		_ = json.NewEncoder(os.Stdout).Encode(rep)
		return 0
	case "install":
		bin, err := os.Executable()
		if err != nil {
			return 20
		}
		home, herr := os.UserHomeDir()
		if herr != nil || home == "" {
			eprintln("supervisor install: HOME is unset; launchd agents need a home directory")
			return 20
		}
		tmpl, err := deployFile("launchd/dev.pve-ci-supervisor.plist.tmpl")
		if err != nil {
			eprintln("supervisor install:", err)
			return 20
		}
		body := strings.ReplaceAll(string(tmpl), "__PVE_CI_BINARY__", bin)
		body = strings.ReplaceAll(body, "__HOME__", home)
		agents := filepath.Join(home, "Library", "LaunchAgents")
		if err := os.MkdirAll(agents, 0o755); err != nil {
			return 20
		}
		// StandardOutPath 的父目录必须存在，否则 launchd 起作业时打不开日志文件、作业直接失败。
		// 新账号（StateDir 尚未创建）也要能装上。
		if err := os.MkdirAll(paths.StateDir(), 0o700); err != nil {
			eprintln("supervisor install: state dir:", err)
			return 20
		}
		if err := os.MkdirAll(filepath.Join(home, ".local", "state", "pve-ci"), 0o700); err != nil {
			eprintln("supervisor install: log dir:", err)
			return 20
		}
		plist := filepath.Join(agents, "dev.pve-ci.supervisor.plist")
		if err := os.WriteFile(plist, []byte(body), 0o644); err != nil {
			return 20
		}
		fmt.Printf("wrote %s\nactivate: launchctl bootstrap gui/$(id -u) %s\n", plist, plist)
		return 0
	case "uninstall":
		home, _ := os.UserHomeDir()
		plist := filepath.Join(home, "Library", "LaunchAgents", "dev.pve-ci.supervisor.plist")
		_ = exec.Command("launchctl", "bootout", fmt.Sprintf("gui/%d", os.Getuid()), plist).Run()
		if err := os.Remove(plist); err != nil && !os.IsNotExist(err) {
			eprintln("supervisor uninstall:", err)
			return 20
		}
		fmt.Println("removed", plist)
		return 0
	}
	eprintln("supervisor: unknown subcommand", args[0])
	return 30
}

// deployFile 先读仓库里的 deploy/（开发时改模板不用重新编译），读不到就退回内嵌副本 ——
// 装到 /usr/local/bin 的二进制没有 ../deploy，此前 supervisor install 在那里直接 exit 20。
func deployFile(rel string) ([]byte, error) {
	if p := findDeployFile(rel); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			return b, nil
		}
	}
	return deploy.FS.ReadFile(rel)
}

func findDeployFile(rel string) string {
	candidates := []string{
		filepath.Join("deploy", rel),
		filepath.Join(filepath.Dir(os.Args[0]), "..", "deploy", rel),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return filepath.Join("deploy", rel)
}

// auditEvents 给出审计窗口的来源：v3 server 模式把 run 生命周期放在 ci.db，
// 没有 JSONL 账本；此前 audit 只读本地账本，server 模式下永远得到"0 条窗口"，
// 所有 root 会话都会被报成 unledgered。v1 本地模式仍读账本。
const auditRunWindowLimit = 10000

func auditEvents(ctx context.Context, stateDir string) ([]ledger.Event, error) {
	dbPath := filepath.Join(stateDir, "ci.db")
	if _, err := os.Stat(dbPath); err == nil {
		if events, ok := auditEventsFromStore(ctx, dbPath); ok {
			return events, nil
		}
		// 有 ci.db 却用不了（未迁移/版本更新/打不开）：退回账本，但必须让人看见，
		// 否则输出只剩"unledgered=全部"，没人知道窗口来源变了。
		eprintf("audit: %s is unusable (not migrated, newer schema, busy or corrupt); falling back to the local ledger\n", dbPath)
	}
	// 没有可读的 v3 库（未建/未迁移/打不开）时退回本地账本，别让 audit 在过渡期直接失败。
	l, err := ledger.Open(paths.LedgerPath(), nil, clock.System())
	if err != nil {
		return nil, err
	}
	return l.Events()
}

// auditEventsFromStore 用 ci.db 里的 run 生命周期构造审计窗口。返回 ok=false 表示
// 这个库不可用（不存在、未迁移、schema 落后），调用方退回账本。
func auditEventsFromStore(ctx context.Context, dbPath string) ([]ledger.Event, bool) {
	st, err := store.Open(dbPath, store.Options{})
	if err != nil {
		return nil, false
	}
	defer st.Close()
	if v, verr := st.SchemaVersion(ctx); verr != nil || v < store.SchemaTargetVersion {
		return nil, false
	}
	runs, err := st.ListRuns(ctx, "", auditRunWindowLimit)
	if err != nil {
		return nil, false
	}
	if len(runs) == auditRunWindowLimit {
		eprintf("audit: only the newest %d runs are used as windows; older root sessions in this window may be reported as unledgered (narrow --since)\n", auditRunWindowLimit)
	}
	// 非 done 的 run 用最后事件时间闭窗：一次 GROUP BY 取全量，避免逐 run 查询。
	lastEvent, lerr := st.LastEventTimes(ctx)
	if lerr != nil {
		// 退回创建时刻会把未收口 run 的窗口塌成零宽、误报其间的合法会话：必须让人看见。
		eprintf("audit: last-event lookup failed (%v); unfinished windows fall back to creation time\n", lerr)
		lastEvent = map[string]time.Time{}
	}
	events := make([]ledger.Event, 0, len(runs)*2)
	for _, r := range runs {
		if r.State == "running" {
			events = append(events, ledger.Event{Type: ledger.TypeRunCreated, RunID: r.ID,
				TS: r.CreatedAt, MonoNS: r.CreatedAt.UnixNano()})
			continue
		}
		// 除 running 外都要闭窗：unreachable 等收不了口的 run 若保持 open，之后所有
		// root 会话都会被算成"已覆盖"，audit 从此静默失效。
		// 收口时刻：finished_at → 该 run 最后一条事件的时间 → 创建时刻。unreachable 在
		// 终态前不写 finished_at，用创建时刻会把窗口塌成零宽，把该 run 期间的合法会话全误报。
		end := r.FinishedAt
		if end.IsZero() {
			if t, ok := lastEvent[r.ID]; ok {
				end = t
			}
		}
		if end.IsZero() {
			if r.State == "queued" {
				// 排队中且还没有任何事件（CreateRun 先落 run 行，事件随后才写）：
				// 不造 [CreatedAt, CreatedAt] 的零宽窗口——这段时间确实没有 run 在跑，
				// 会话按未记账处理（保守方向），也不会静默冒充"已覆盖"。
				continue
			}
			end = r.CreatedAt
		}
		events = append(events, ledger.Event{Type: ledger.TypeRunCreated, RunID: r.ID,
			TS: r.CreatedAt, MonoNS: r.CreatedAt.UnixNano()})
		events = append(events, ledger.Event{Type: ledger.TypeVerdictFinal, RunID: r.ID,
			TS: end, MonoNS: end.UnixNano()})
	}
	return events, true
}

// runAuditRemote 读 server 的审计流水（GET /v1/audit）。输出与其余远程动词一致：
// 统一 JSON，交给 jq 而不是让 CLI 摆一列列宽。
func runAuditRemote(server, cacert, pat, project string) int {
	c, _, err := newClient(&server, &cacert, &pat)
	if err != nil {
		eprintln("audit:", err)
		return 30
	}
	b, err := c.Audit(context.Background(), project)
	if err != nil {
		eprintln("audit:", err)
		return serverErrorExit(err)
	}
	return printJSON(b)
}

// auditLocalFailureHint 给本地核对失败补一句可执行的下一步。
// v3 部署里工作站到宿主的 SSH 通道是不开放的（动词只在控制器到宿主的强制命令通道上跑），
// 所以这条失败在客户端机器上是常态，不是环境坏了；服务端审计流水要用 --server 读。
func auditLocalFailureHint(err error) string {
	return "audit: 本机核对走的是 v1 的 SSH 会话时间线。若你在连 v3 server，" +
		"服务端审计流水在库里，用 `pve-ci audit --server <url> [--project <p>] --json` 读" +
		"（需 read_audit）；真要跑本机核对则按 deploy/pve-host 装好宿主侧通道"
}

// runAudit：拉 SSH 会话时间线 vs 账本窗口。
func runAudit(args []string) int {
	fs := flag.NewFlagSet("audit", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	since := fs.String("since", "7 days ago", "journalctl --since")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	server, pat, cacert := remoteFlags(fs)
	project := fs.String("project", "", "server 审计：只看该项目的流水")
	local := fs.Bool("local", false, "强制本地核对（SSH 会话 vs 账本），即使有 server 目标")
	_ = fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if *local && *server != "" {
		eprintln("audit: --local 与 --server 互斥")
		return 30
	}
	// 显式 --server 才读 server 的审计流水：v3 的写操作留痕都在 server 库里，
	// 本地那份「SSH 会话 vs 账本」核对看不到它们。
	if *server != "" {
		return runAuditRemote(*server, *cacert, *pat, *project)
	}
	printServerModeLedgerHint("audit")

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		eprintln("audit:", err)
		return cliexit.SchemaInvalid
	}
	tr := pvetransport.New(cfg)
	out, err := tr.SSHAudit(context.Background(), *since)
	if err != nil {
		eprintln("audit: read journal:", err)
		eprintln(auditLocalFailureHint(err))
		return 20
	}
	var sessions []supervisor.Session
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "Accepted publickey") && !strings.Contains(line, "Accepted password") {
			continue
		}
		ts := line
		if i := strings.Index(line, " "); i > 0 {
			ts = line[:i]
		}
		if t, ok := supervisor.ParseJournalTimestamp(ts); ok {
			sessions = append(sessions, supervisor.Session{Begin: t, End: t.Add(time.Minute), Who: "root"})
		}
	}
	events, err := auditEvents(context.Background(), paths.StateDir())
	if err != nil {
		eprintln("audit:", err)
		return 20
	}
	findings, err := supervisor.RunAudit(sessions, events)
	if err != nil {
		eprintln("audit:", err)
		return 20
	}
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"sessions": len(sessions), "findings": findings})
	} else {
		fmt.Printf("sessions=%d unledgered=%d\n", len(sessions), len(findings))
		for _, f := range findings {
			fmt.Printf("  %s %s\n", f.Kind, f.Detail)
		}
	}
	if len(findings) > 0 {
		return 1
	}
	return 0
}
