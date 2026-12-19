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
	"github.com/MisonL/pve-ci/internal/supervisor"
)

func runSupervisor(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: pve-ci supervisor tick|install|uninstall")
		return 30
	}
	switch args[0] {
	case "tick":
		cfg, err := loadConfig(filepath.Join(paths.ConfigDir(), "default.json"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "supervisor tick:", err)
			return 40
		}
		l, err := ledger.Open(paths.LedgerPath(), nil, clock.System())
		if err != nil {
			fmt.Fprintln(os.Stderr, "supervisor tick:", err)
			return 20
		}
		key, kerr := secrets.LoadOrCreateChecked(filepath.Join(paths.StateDir(), "reap-hmac.key"), paths.StateDir())
		if kerr != nil {
			fmt.Fprintln(os.Stderr, "supervisor tick:", kerr)
			return 20
		}
		rep, err := supervisor.Tick(context.Background(), supervisor.Deps{
			T: pvetransport.New(cfg), L: l, Cfg: cfg,
			StateDir: paths.StateDir(), Now: time.Now, Key: key,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "supervisor tick:", err)
			return 20
		}
		// 告警同时落 durable 文件（watch-alerts.sh 投递）：launchd 会话没人盯着 stdout。
		if aerr := persistSupervisorAlerts(paths.StateDir(), rep, time.Now()); aerr != nil {
			fmt.Fprintln(os.Stderr, "supervisor tick: alert file:", aerr)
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
			fmt.Fprintln(os.Stderr, "supervisor install:", err)
			return 20
		}
		body := strings.ReplaceAll(string(tmpl), "__PVE_CI_BINARY__", bin)
		body = strings.ReplaceAll(body, "__HOME__", home)
		agents := filepath.Join(home, "Library", "LaunchAgents")
		if err := os.MkdirAll(agents, 0o755); err != nil {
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
			fmt.Fprintln(os.Stderr, "supervisor uninstall:", err)
			return 20
		}
		fmt.Println("removed", plist)
		return 0
	}
	fmt.Fprintln(os.Stderr, "supervisor: unknown subcommand", args[0])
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

// runAudit：拉 SSH 会话时间线 vs 账本窗口。
func runAudit(args []string) int {
	fs := flag.NewFlagSet("audit", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	since := fs.String("since", "7 days ago", "journalctl --since")
	_ = fs.Parse(args)
	printServerModeLedgerHint("audit")

	cfg, err := loadConfig(filepath.Join(paths.ConfigDir(), "default.json"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "audit:", err)
		return 40
	}
	tr := pvetransport.New(cfg)
	out, err := tr.SSHAudit(context.Background(), *since)
	if err != nil {
		fmt.Fprintln(os.Stderr, "audit: read journal:", err)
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
	l, err := ledger.Open(paths.LedgerPath(), nil, clock.System())
	if err != nil {
		fmt.Fprintln(os.Stderr, "audit:", err)
		return 20
	}
	events, err := l.Events()
	if err != nil {
		fmt.Fprintln(os.Stderr, "audit:", err)
		return 20
	}
	findings, err := supervisor.RunAudit(sessions, events)
	if err != nil {
		fmt.Fprintln(os.Stderr, "audit:", err)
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
