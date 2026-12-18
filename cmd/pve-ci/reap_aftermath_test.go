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
	a := reapAfterExecute(true, "/state", &config.Config{}, time.Unix(1700000000, 0),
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
	a := reapAfterExecute(false, "/state", cfg, now,
		func() ([]string, error) { return []string{"ci-old.iso"}, errors.New("iso scan failed") },
		func(stateDir string, c *config.Config, n time.Time) ([]string, error) {
			gotDir, gotNow = stateDir, n
			if c != cfg {
				t.Errorf("gc got cfg %p, want %p", c, cfg)
			}
			return []string{"prod-1"}, nil
		})
	if gotDir != "/state" || !gotNow.Equal(now) {
		t.Fatalf("gc args = (%q, %v)", gotDir, gotNow)
	}
	if a.ISOErr == nil || a.ProductErr != nil {
		t.Fatalf("aftermath = %+v", a)
	}
	if code := reapExitCode(false, pipeline.ExecReport{}, a); code != 20 {
		t.Errorf("iso scan failure exit = %d, want 20", code)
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

// --json 输出必须带上清理结果，调度器据此判断是否有残留。
func TestReapJSONCarriesCleanupResults(t *testing.T) {
	m := reapJSON(true, nil, pipeline.ExecReport{}, reapAftermath{ISOs: []string{"ci-a.iso"}, Products: []string{"p1"}})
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
