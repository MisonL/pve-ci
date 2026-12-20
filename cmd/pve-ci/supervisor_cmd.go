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
		cfg, err := loadConfig(*cfgPath)
		if err != nil {
			eprintln("supervisor tick:", err)
			return 40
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
		home, _ := os.UserHomeDir()
		tmpl, err := os.ReadFile(findDeployFile("launchd/dev.pve-ci-supervisor.plist.tmpl"))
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
func auditEvents(ctx context.Context, stateDir string) ([]ledger.Event, error) {
	if _, err := os.Stat(filepath.Join(stateDir, "ci.db")); err == nil {
		st, err := store.Open(filepath.Join(stateDir, "ci.db"), store.Options{})
		if err != nil {
			return nil, err
		}
		defer st.Close()
		runs, err := st.ListRuns(ctx, "", 10000)
		if err != nil {
			return nil, err
		}
		events := make([]ledger.Event, 0, len(runs)*2)
		for _, r := range runs {
			events = append(events, ledger.Event{Type: ledger.TypeRunCreated, RunID: r.ID,
				TS: r.CreatedAt, MonoNS: r.CreatedAt.UnixNano()})
			if r.State == "done" && !r.FinishedAt.IsZero() {
				events = append(events, ledger.Event{Type: ledger.TypeVerdictFinal, RunID: r.ID,
					TS: r.FinishedAt, MonoNS: r.FinishedAt.UnixNano()})
			}
		}
		return events, nil
	}
	l, err := ledger.Open(paths.LedgerPath(), nil, clock.System())
	if err != nil {
		return nil, err
	}
	return l.Events()
}

// runAudit：拉 SSH 会话时间线 vs 账本窗口。
func runAudit(args []string) int {
	fs := flag.NewFlagSet("audit", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	since := fs.String("since", "7 days ago", "journalctl --since")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	_ = fs.Parse(args)
	printServerModeLedgerHint("audit")

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		eprintln("audit:", err)
		return 40
	}
	tr := pvetransport.New(cfg)
	out, err := tr.SSHAudit(context.Background(), *since)
	if err != nil {
		eprintln("audit: read journal:", err)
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
