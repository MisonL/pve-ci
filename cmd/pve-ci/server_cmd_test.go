package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/store"
)

// v3 server 周期 GC 必须清理 products：缓存窗内被引用的保留，超窗未引用且过期才删。
func TestPruneProductsRespectsCacheRefsAndAge(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	line := `{"fullKey":"fk1","runId":"r1","seq":1,"terminalAt":"` +
		now.Add(-time.Hour).Format(time.RFC3339) + `","status":"passed","evidence":"this-run","productsSha":"keepsha"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "cache.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"keepsha", "oldsha", "newsha"} {
		d := filepath.Join(dir, "products", name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "f.bin"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-20 * 24 * time.Hour)
		if name == "newsha" {
			mt = now.Add(-time.Hour)
		}
		// 写完文件再改目录 mtime（写文件会刷新目录 mtime）。
		if err := os.Chtimes(d, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := pruneProducts(dir, 7*24*time.Hour, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != "oldsha" {
		t.Fatalf("removed = %v, want [oldsha]", removed)
	}
}

// 归档 GC 引用集必须同时覆盖：非终态 run（running/unreachable）与仍在保留现场窗口内
// （verdict.cleanup.retainUntil > now）的 done run。保留期过了的 done run 不再受保护。
func TestArchiveRefsProtectNonTerminalAndRetainedRuns(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	mk := func(id, key string) *store.Run {
		run, _, err := st.CreateRun(ctx, store.CreateRunParams{
			ID: id, Project: "p1", Actor: "u1", Cluster: "c1", PreKey: "pk",
			TarSHA: "tar1", ConfigSHA: "cfg1", FlagsJSON: "{}", IdempotencyKey: key, RequestHash: "rh-" + key,
		})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	running := mk("20261216T010101-p1-refs", "refs")
	if _, err := st.TransitionRun(ctx, running.ID, "queued", "running", running.Epoch); err != nil {
		t.Fatal(err)
	}
	finish := func(id string) {
		cur, err := st.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.TransitionRun(ctx, id, "queued", "running", cur.Epoch); err != nil {
			t.Fatal(err)
		}
		cur, _ = st.GetRun(ctx, id)
		if _, err := st.TransitionRun(ctx, id, "running", "done", cur.Epoch); err != nil {
			t.Fatal(err)
		}
	}
	retained := mk("20261216T010102-p1-keep", "keep")
	if err := st.SetVerdict(ctx, retained.ID, []byte(`{"status":"failed","cleanup":{"retainUntil":"`+
		now.Add(time.Hour).Format(time.RFC3339)+`"}}`)); err != nil {
		t.Fatal(err)
	}
	finish(retained.ID)
	expired := mk("20261216T010103-p1-past", "past")
	if err := st.SetVerdict(ctx, expired.ID, []byte(`{"status":"failed","cleanup":{"retainUntil":"`+
		now.Add(-time.Hour).Format(time.RFC3339)+`"}}`)); err != nil {
		t.Fatal(err)
	}
	finish(expired.ID)

	refs, err := archiveRefs(ctx, st, now)
	if err != nil {
		t.Fatal(err)
	}
	if !refs[running.ID] {
		t.Fatalf("non-terminal run %s missing from archive refs: %v", running.ID, refs)
	}
	if !refs[retained.ID] {
		t.Fatalf("retained run %s missing from archive refs: %v", retained.ID, refs)
	}
	if refs[expired.ID] {
		t.Fatalf("expired retain run %s must not be referenced: %v", expired.ID, refs)
	}
}

// CLI 本地 reap 没有常驻 server：产物 GC 必须由 reap 在持锁期间自己执行（评审第 4 轮）。
// 保留窗沿用 productGCWindow 的 7 天下限，缓存引用与 age 判定复用 pruneProducts。
func TestLocalProductsGCAppliesWindowFloor(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		age  time.Duration
	}{
		{"young", 3 * 24 * time.Hour},
		{"old", 8 * 24 * time.Hour},
	} {
		d := filepath.Join(dir, "products", c.name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "f.bin"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-c.age)
		if err := os.Chtimes(d, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{}
	cfg.Reuse.MaxCacheAgeHours = 1 // 低于 7 天下限：仍应按 7 天窗口保留 young
	removed, err := localProductsGC(dir, cfg, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != "old" {
		t.Fatalf("removed = %v, want [old]", removed)
	}
}

func TestMirrorStartupProbeFailureIsLoggedAndAudited(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ci.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fake := pvetransport.NewFake().On("LogMirrorPut", nil, errors.New("mirror root mismatch"))
	cfg := &config.Config{MirrorRoot: "/srv/pve-data"}
	var log bytes.Buffer
	checkMirrorOnStartup(ctx, fake, cfg, st, &log)
	if !strings.Contains(log.String(), "state=fail") {
		t.Fatalf("probe failure must be logged, got %q", log.String())
	}
	rows, err := st.ListAudit(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	// 审计 result 用统一词表（ok/denied/failed/error）；preflight 的 state 词表另算（fail/warn/ok）。
	if len(rows) != 1 || rows[0].Action != "mirror_probe" || rows[0].Result != "failed" {
		t.Fatalf("probe failure audit = %+v", rows)
	}
}

// 启动 schema 门禁：落后提示跑 migrate、超前提示换二进制、相等放行（v3 §17.5 / §25.7：只校验不迁移）。
func TestServerSchemaGate(t *testing.T) {
	if msg, code := serverSchemaGate(store.SchemaTargetVersion); msg != "" || code != 0 {
		t.Fatalf("matching version must pass the gate: msg=%q code=%d", msg, code)
	}
	if msg, code := serverSchemaGate(store.SchemaTargetVersion - 1); code != 30 || !strings.Contains(msg, "server migrate") {
		t.Fatalf("behind version must ask for server migrate: msg=%q code=%d", msg, code)
	}
	if msg, code := serverSchemaGate(store.SchemaTargetVersion + 1); code != 30 || !strings.Contains(msg, "newer") {
		t.Fatalf("newer database must be refused with a binary-too-old hint: msg=%q code=%d", msg, code)
	}
	if msg, code := serverSchemaGate(0); code != 30 || !strings.Contains(msg, "server migrate") {
		t.Fatalf("unmigrated database must ask for server migrate: msg=%q code=%d", msg, code)
	}
}
