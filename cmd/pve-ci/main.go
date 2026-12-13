package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"example.local/pve-ci/internal/clock"
	"example.local/pve-ci/internal/config"
	"example.local/pve-ci/internal/ledger"
	"example.local/pve-ci/internal/lock"
	"example.local/pve-ci/internal/paths"
	"example.local/pve-ci/internal/pipeline"
	"example.local/pve-ci/internal/pvetransport"
	"example.local/pve-ci/internal/templateverify"
	"example.local/pve-ci/internal/version"
)

func main() {
	showVersion := flag.Bool("version", false, "print CLI version and skill contract version")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: pve-ci [--version] <command> [flags]\ncommands: template verify\n")
	}
	flag.Parse()

	args := flag.Args()
	switch {
	case *showVersion:
		fmt.Printf("%s (contract %s)\n", version.Version, version.ContractVersion)
	case len(args) >= 2 && args[0] == "template" && args[1] == "verify":
		os.Exit(runTemplateVerify(args[2:]))
	case len(args) >= 1 && args[0] == "status":
		os.Exit(runStatus(args[1:]))
	default:
		flag.Usage()
		os.Exit(30)
	}
}

func loadConfig(displayPath string) (*config.Config, error) {
	return config.Load(displayPath)
}

func runStatus(args []string) int {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	reconcile := fs.Bool("reconcile", false, "reconcile ledger with PVE reality (takes the writer lock)")
	runIDFilter := fs.String("run-id", "", "only this run")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	_ = fs.Parse(args)

	var epoch ledger.EpochSource
	var tok *lock.Token
	var err error
	if *reconcile {
		cfg, err := loadConfig(*cfgPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "status: %v\n", err)
			return 40
		}
		tok, err = lock.Acquire(paths.StateDir(), lock.LeaseSpec{PID: os.Getpid(), TTL: 90 * time.Second})
		if err != nil {
			var held *lock.ErrHeld
			if errors.As(err, &held) {
				fmt.Fprintf(os.Stderr, "status: %v (mode=attach/queue)\n", err)
				return 22
			}
			fmt.Fprintf(os.Stderr, "status: %v\n", err)
			return 20
		}
		defer tok.Release()
		epoch = tok
		l, err := ledger.Open(paths.LedgerPath(), epoch, clock.System())
		if err != nil {
			fmt.Fprintf(os.Stderr, "status: %v\n", err)
			return 20
		}
		rep, err := pipeline.Reconcile(context.Background(), pvetransport.New(cfg), l, clock.System(), cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "status: reconcile: %v\n", err)
			return 20
		}
		if *jsonOut {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"reconcile": rep})
		} else {
			fmt.Printf("reconcile: adopted=%v lost=%v abandoned=%v freed=%v residues=%v waiting=%v\n",
				rep.Adopted, rep.Lost, rep.Abandoned, rep.Freed, rep.Residues, rep.WaitingForTask)
		}
	}
	l, err := ledger.Open(paths.LedgerPath(), epoch, clock.System())
	if err != nil {
		fmt.Fprintf(os.Stderr, "status: %v\n", err)
		return 20
	}
	v, err := l.View()
	if err != nil {
		fmt.Fprintf(os.Stderr, "status: %v\n", err)
		return 20
	}
	type runOut struct {
		RunID       string     `json:"runId"`
		Status      string     `json:"status"`
		Terminal    bool       `json:"terminal"`
		RetainUntil *time.Time `json:"retainUntil,omitempty"`
	}
	var runs []runOut
	for id, rs := range v.Runs {
		if *runIDFilter != "" && id != *runIDFilter {
			continue
		}
		runs = append(runs, runOut{RunID: id, Status: rs.Status, Terminal: rs.Terminal, RetainUntil: rs.RetainUntil})
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].RunID < runs[j].RunID })
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"runs": runs})
	} else {
		for _, r := range runs {
			fmt.Printf("%s  %-12s terminal=%v\n", r.RunID, r.Status, r.Terminal)
		}
	}
	return 0
}

func runTemplateVerify(args []string) int {
	fs := flag.NewFlagSet("template verify", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	_ = fs.Parse(args)

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "template verify: %v\n", err)
		return 40
	}
	tr := pvetransport.New(cfg)
	res, err := templateverify.Run(context.Background(), tr, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "template verify: %v\n", err)
		return 40
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	} else {
		for _, c := range res.Checks {
			state := "ok"
			if !c.OK {
				state = "FAIL"
			}
			fmt.Printf("%-14s %-4s %s\n", c.ID, state, c.Detail)
		}
	}
	if !res.OK() {
		return 40
	}
	return 0
}
