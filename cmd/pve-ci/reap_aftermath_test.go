package main

import (
	"errors"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/pipeline"
)

// dry-run 预览不得删除任何东西：两个清理步骤都必须不被调用。
func TestReapAfterExecuteSkipsHooksOnDryRun(t *testing.T) {
	isoCalls, gcCalls := 0, 0
	a := reapAfterExecute(true, "/state", &config.Config{}, func() time.Time { return time.Unix(1700000000, 0) },
		func() ([]string, error) { isoCalls++; return []string{"ci-x.iso"}, nil },
		func(string, *config.Config, time.Time) ([]string, error) { gcCalls++; return []string{"p"}, nil })
	if isoCalls != 0 || gcCalls != 0 {
		t.Fatalf("dry-run must not clean up: iso=%d gc=%d", isoCalls, gcCalls)
	}
	if len(a.ISOs) != 0 || len(a.Products) != 0 {
		t.Fatalf("dry-run aftermath must be empty: %+v", a)
	}
	if code := reapExitCode(true, pipeline.ExecReport{Errors: []string{"boom"}}, a); code != 0 {
		t.Errorf("dry-run exit = %d, want 0", code)
	}
}

// 执行模式：清理参数按传入的 stateDir/cfg/now 转发，错误保留（不静默吞掉）。
func TestReapAfterExecuteRunsHooksAndKeepsErrors(t *testing.T) {
	cfg := &config.Config{}
	cfg.Storage.ISO = "hdd"
	now := time.Unix(1700000123, 0)
	var gotDir string
	var gotNow time.Time
	var order []string
	a := reapAfterExecute(false, "/state", cfg, func() time.Time { return now },
		func() ([]string, error) {
			order = append(order, "iso")
			return []string{"ci-old.iso"}, errors.New("iso scan failed")
		},
		func(stateDir string, c *config.Config, n time.Time) ([]string, error) {
			order = append(order, "gc")
			gotDir, gotNow = stateDir, n
			if c != cfg {
				t.Errorf("gc got cfg %p, want %p", c, cfg)
			}
			return []string{"prod-1"}, nil
		})
	if gotDir != "/state" || !gotNow.Equal(now) {
		t.Fatalf("gc args = (%q, %v)", gotDir, gotNow)
	}
	if len(order) != 2 || order[0] != "iso" || order[1] != "gc" {
		t.Fatalf("cleanup order = %v, want [iso gc]", order)
	}
	if a.ISOErr == nil || a.ProductErr != nil {
		t.Fatalf("aftermath = %+v", a)
	}
	if code := reapExitCode(false, pipeline.ExecReport{}, a); code != 20 {
		t.Errorf("iso scan failure exit = %d, want 20", code)
	}
	// 产物 GC 的错误同样必须保留（不能只留结果、吞掉 err）。
	gcErr := errors.New("gc failed")
	a2 := reapAfterExecute(false, "/state", cfg, func() time.Time { return now },
		func() ([]string, error) { return []string{"ci.iso"}, nil },
		func(string, *config.Config, time.Time) ([]string, error) { return []string{"p"}, gcErr })
	if !errors.Is(a2.ProductErr, gcErr) {
		t.Fatalf("gc error dropped: %+v", a2)
	}
	clean := reapAftermath{ISOs: []string{"a"}, Products: []string{"p"}}
	if code := reapExitCode(false, pipeline.ExecReport{}, clean); code != 0 {
		t.Errorf("clean execute exit = %d, want 0", code)
	}
	if code := reapExitCode(false, pipeline.ExecReport{Errors: []string{"destroy failed"}}, clean); code != 20 {
		t.Errorf("exec error exit = %d, want 20", code)
	}
	gcFail := reapAftermath{ProductErr: errors.New("gc failed")}
	if code := reapExitCode(false, pipeline.ExecReport{}, gcFail); code != 20 {
		t.Errorf("gc error exit = %d, want 20", code)
	}
}

// GC 时钟必须在 ISO 扫描之后才取：reap 可能跑几分钟，提前捕获的 now 会让刚过保留窗的
// 产物多留一整个窗口。变异测试（把 now() 挪到 orphanISOs() 之前）会让本用例变红。
func TestReapAfterExecuteTakesClockAfterISOScan(t *testing.T) {
	var order []string
	a := reapAfterExecute(false, "/state", &config.Config{},
		func() time.Time { order = append(order, "now"); return time.Unix(1700000000, 0) },
		func() ([]string, error) { order = append(order, "iso"); return nil, nil },
		func(string, *config.Config, time.Time) ([]string, error) {
			order = append(order, "gc")
			return nil, nil
		})
	if len(order) != 3 || order[0] != "iso" || order[1] != "now" || order[2] != "gc" {
		t.Fatalf("cleanup order = %v, want [iso now gc]", order)
	}
	if a.ISOErr != nil || a.ProductErr != nil {
		t.Fatalf("aftermath = %+v", a)
	}
}

// --json 输出必须带上清理结果，供日志留档与人工核对（reap.sh 只把 --json 转发到 stdout，
// 不解析字段）。
func TestReapJSONCarriesCleanupResults(t *testing.T) {
	plan := []pipeline.Action{{VMID: 950, Class: "orphan", Reason: "no run"}}
	rep := pipeline.ExecReport{Destroyed: []int{950}, Errors: []string{"e"}}
	m := reapJSON(true, plan, rep, reapAftermath{ISOs: []string{"ci-a.iso"}, Products: []string{"p1"}})
	if got, ok := m["plan"].([]pipeline.Action); !ok || len(got) != 1 || got[0].VMID != 950 {
		t.Errorf("plan = %#v", m["plan"])
	}
	if got, ok := m["exec"].(pipeline.ExecReport); !ok || len(got.Errors) != 1 || len(got.Destroyed) != 1 {
		t.Errorf("exec = %#v", m["exec"])
	}
	if m["dryRun"] != true {
		t.Errorf("dryRun = %v", m["dryRun"])
	}
	if got, ok := m["prunedProducts"].([]string); !ok || len(got) != 1 || got[0] != "p1" {
		t.Errorf("prunedProducts = %#v", m["prunedProducts"])
	}
	if got, ok := m["isosDeleted"].([]string); !ok || len(got) != 1 {
		t.Errorf("isosDeleted = %#v", m["isosDeleted"])
	}
}
