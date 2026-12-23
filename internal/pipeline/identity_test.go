package pipeline

import (
	"path/filepath"
	"testing"
	"time"
)

func baseInputs() IdentityInputs {
	return IdentityInputs{
		GitHead:          "dde3e02",
		TrackedDiff:      "diff-aaa",
		WorktreeSnapshot: "wt-aaa",
		StageManifestSHA: "man-aaa",
		CIJSONRaw:        []byte(`{"schemaVersion":2}`),
		CLIVersion:       "0.1.0",
		GuestScriptsSHA:  "gs-aaa",
		TemplateSelect:   "vmid:899",
		TemplateDigest:   "tpl-aaa",
		PVEVersion:       "9.3.1",
		MachineType:      "pc-q35-10.0",
		BuildEnvSHA:      "env-aaa",
		ProductsSHA:      "prod-aaa",
	}
}

// v3 §13.1：preKey 必须绑定工作树快照而非 HEAD——同 HEAD 不同脏工作树不得错误合并。
func TestPreKeyBindsWorktreeNotHead(t *testing.T) {
	a := baseInputs()
	b := baseInputs()
	b.WorktreeSnapshot = "wt-bbb"
	pa, _, _ := Compute(a)
	pb, _, _ := Compute(b)
	if pa == pb {
		t.Fatal("same HEAD but different worktree snapshot must yield different preKey")
	}
	// 同一输入两次计算一致
	pa2, _, _ := Compute(a)
	if pa != pa2 {
		t.Fatal("identity must be deterministic")
	}
	// 任一字段变化 → 相应键必须变化（ProductsSHA 只进 fullKey/identity：
	// preKey 构建前必可算；fullKey 绑定执行环境 envFingerprint（PVE/QEMU/machine/CPU/VM 配置））
	mutations := []struct {
		mut           func(*IdentityInputs)
		pre, full, id bool
	}{
		{func(i *IdentityInputs) { i.GitHead = "x" }, true, true, true},
		{func(i *IdentityInputs) { i.TrackedDiff = "x" }, true, true, true},
		{func(i *IdentityInputs) { i.StageManifestSHA = "x" }, false, false, true},
		{func(i *IdentityInputs) { i.CIJSONRaw = []byte(`{"schemaVersion":3}`) }, true, true, true},
		{func(i *IdentityInputs) { i.CLIVersion = "x" }, true, true, true},
		{func(i *IdentityInputs) { i.GuestScriptsSHA = "x" }, true, true, true},
		{func(i *IdentityInputs) { i.TemplateSelect = "vmid:9" }, true, true, true},
		{func(i *IdentityInputs) { i.TemplateDigest = "x" }, false, true, true},
		{func(i *IdentityInputs) { i.PVEVersion = "x" }, false, true, true},
		{func(i *IdentityInputs) { i.MachineType = "x" }, false, true, true},
		{func(i *IdentityInputs) { i.CPUModel = "x" }, false, true, true},
		{func(i *IdentityInputs) { i.VMConfigSHA = "x" }, false, true, true},
		{func(i *IdentityInputs) { i.BuildEnvSHA = "x" }, false, true, true},
		{func(i *IdentityInputs) { i.ProductsSHA = "x" }, false, true, true},
		{func(i *IdentityInputs) { i.Project = "other-project" }, true, true, true},
	}
	for idx, m := range mutations {
		c := baseInputs()
		m.mut(&c)
		pc, fc, ic := Compute(c)
		if (pc != pa) != m.pre {
			t.Errorf("mutation %d preKey changed=%v, want %v", idx, pc != pa, m.pre)
		}
		if (fc != mustFullKey(t, a)) != m.full {
			t.Errorf("mutation %d fullKey changed=%v, want %v", idx, fc != mustFullKey(t, a), m.full)
		}
		if (ic != mustIdentity(t, a)) != m.id {
			t.Errorf("mutation %d identity changed=%v, want %v", idx, ic != mustIdentity(t, a), m.id)
		}
	}
}

func mustFullKey(t *testing.T, in IdentityInputs) string {
	_, f, _ := Compute(in)
	return f
}

func mustIdentity(t *testing.T, in IdentityInputs) string {
	_, _, i := Compute(in)
	return i
}

func TestIdentityGoldenFormat(t *testing.T) {
	p, f, i := Compute(baseInputs())
	for name, val := range map[string]string{"preKey": p, "fullKey": f, "identity": i} {
		if len(val) != 64 {
			t.Errorf("%s length = %d, want 64 hex", name, len(val))
		}
		for _, r := range val {
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
				t.Fatalf("%s must be lowercase hex, got %q", name, val)
			}
		}
	}
	// preKey/fullKey/identity 互不相同（三段递进）
	if p == f || f == i || p == i {
		t.Fatal("preKey/fullKey/identity must differ")
	}
}

func TestCacheOldGreenCannotOverrideNewRed(t *testing.T) {
	c, err := OpenCache(filepath.Join(t.TempDir(), "cache.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	// seq 1 绿，seq 2 红（同一 fullKey）
	if err := c.Record(CacheEntry{FullKey: "fk", RunID: "r1", Seq: 1, TerminalAt: now.Add(-2 * time.Hour), Status: "passed", Evidence: "this-run"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Record(CacheEntry{FullKey: "fk", RunID: "r2", Seq: 2, TerminalAt: now.Add(-time.Hour), Status: "failed", Evidence: "this-run"}); err != nil {
		t.Fatal(err)
	}
	if hit, ok := c.Lookup("fk", 72*time.Hour, now, true); ok {
		t.Fatalf("newer failure must force a real run, got hit %+v", hit)
	}
	// 重新打开后判定不变（持久化）
	c2, err := OpenCache(c.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c2.Lookup("fk", 72*time.Hour, now, true); ok {
		t.Fatal("cache must persist the red-over-green rule")
	}
}

func TestCacheRequiresProductAddressability(t *testing.T) {
	c, err := OpenCache(filepath.Join(t.TempDir(), "cache.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	_ = c.Record(CacheEntry{FullKey: "fk", RunID: "r1", Seq: 1, TerminalAt: now, Status: "passed", Evidence: "this-run", ProductsSHA: "prod-x"})
	if _, ok := c.Lookup("fk", 72*time.Hour, now, false); ok {
		t.Fatal("no_change requires content-addressed products to exist")
	}
	hit, ok := c.Lookup("fk", 72*time.Hour, now, true)
	if !ok || hit.RunID != "r1" {
		t.Fatalf("fresh passed entry with products must hit, got %+v ok=%v", hit, ok)
	}
	// 过期不命中
	if _, ok := c.Lookup("fk", 72*time.Hour, now.Add(73*time.Hour), true); ok {
		t.Fatal("stale entry must miss")
	}
	// evidence=cache 的旧条目不得再短路（防缓存洗白）
	_ = c.Record(CacheEntry{FullKey: "fk2", RunID: "r3", Seq: 3, TerminalAt: now, Status: "passed", Evidence: "cache"})
	if _, ok := c.Lookup("fk2", 72*time.Hour, now, true); ok {
		t.Fatal("evidence=cache entry must not short-circuit")
	}
}
