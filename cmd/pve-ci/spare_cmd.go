// pve-ci spare status|provision：warm spare 的显式管理（run 成功后会自建，这里是手动入口）。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/cliexit"
	"github.com/MisonL/pve-ci/internal/clock"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/lock"
	"github.com/MisonL/pve-ci/internal/paths"
	"github.com/MisonL/pve-ci/internal/pipeline"
	"github.com/MisonL/pve-ci/internal/pvetransport"
)

func runSpareStatus(args []string) int {
	fs := flag.NewFlagSet("spare status", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	_ = fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	printServerModeLedgerHint("spare status")
	l, err := ledger.Open(paths.LedgerPath(), nil, clock.System())
	if err != nil {
		eprintln("spare status:", err)
		return 20
	}
	evs, err := l.Events()
	if err != nil {
		eprintln("spare status:", err)
		return 20
	}
	ready := map[int]bool{}
	for _, e := range evs {
		switch e.Type {
		case ledger.TypeSpareProvisioned:
			if vmid, ok := eventInt(e.Data, "vmid"); ok {
				ready[vmid] = true
			}
		case ledger.TypeSpareConsumed, ledger.TypeSpareDiscarded, ledger.TypeDestroyed:
			if vmid, ok := eventInt(e.Data, "vmid"); ok {
				delete(ready, vmid)
			}
		}
	}
	ids := []int{}
	for v := range ready {
		ids = append(ids, v)
	}
	sort.Ints(ids)
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"readySpares": ids})
	} else {
		fmt.Printf("readySpares=%v\n", ids)
	}
	return 0
}

func runSpareProvision(args []string) int {
	fs := flag.NewFlagSet("spare provision", flag.ExitOnError)
	ciFile := fs.String("ci-file", "ci.json", "project ci.json")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	_ = fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if refuseV1VerbInServerMode("spare provision", "server 的 clone 路径（`pve-ci run submit`，模板由 server 管理）") {
		return 30
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		eprintln("spare provision:", err)
		return cliexit.SchemaInvalid
	}
	ci, err := ciproj.Load(*ciFile)
	if err != nil {
		eprintln("spare provision:", err)
		return cliexit.SchemaInvalid
	}
	key, err := loadHMACKey()
	if err != nil {
		eprintln("spare provision:", err)
		return cliexit.Infra
	}
	tok, err := lock.Acquire(paths.StateDir(), lock.LeaseSpec{PID: os.Getpid(), TTL: 120 * time.Second})
	if err != nil {
		eprintln("spare provision:", err)
		return cliexit.QueueRefused
	}
	defer tok.Release()
	l, err := ledger.Open(paths.LedgerPath(), tok, clock.System())
	if err != nil {
		eprintln("spare provision:", err)
		return cliexit.Infra
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	tr := pvetransport.New(cfg)
	view, err := l.View()
	if err != nil {
		eprintln("spare provision: view:", err)
		return cliexit.Infra
	}
	rows, err := tr.QmList(ctx)
	if err != nil {
		eprintln("spare provision: qm list:", err)
		return cliexit.Infra
	}
	if ci.Policy.Reuse.WarmSpare <= 0 {
		eprintln("spare provision: project policy disables warm spare")
		return cliexit.SchemaInvalid
	}
	if ready, rerr := pipeline.ReadySpares(l); rerr == nil && len(ready) >= ci.Policy.Reuse.WarmSpare {
		fmt.Printf("already have %d ready spare(s): %v (target %d)\n", len(ready), ready, ci.Policy.Reuse.WarmSpare)
		return 0
	}
	used := map[int]bool{}
	for _, r := range rows {
		used[r.VMID] = true
	}
	for vmid := cfg.VMID.CIStart; vmid <= cfg.VMID.CIEnd; vmid++ {
		if used[vmid] {
			continue
		}
		if _, alloc := view.VMIDsAllocated[vmid]; alloc {
			continue
		}
		// 模板以控制面配置为准：传输层按 cfg.VMID.Template 校验 clone 源，
		// ci.json 的 vm.template 若与之不一致（历史配置），用 ci 值只会得到 ErrTokenInvalid。
		if err := pipeline.ProvisionSpare(ctx, tr, l, key, vmid, cfg.VMID.Template, time.Now()); err != nil {
			eprintln("spare provision:", err)
			return cliexit.Infra
		}
		fmt.Printf("provisioned spare vm %d\n", vmid)
		return 0
	}
	eprintln("spare provision: no free vmid")
	return cliexit.Infra
}

func eventInt(data map[string]any, key string) (int, bool) {
	if data == nil {
		return 0, false
	}
	switch n := data[key].(type) {
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	case float64:
		return int(n), true
	case int:
		return n, true
	}
	return 0, false
}
