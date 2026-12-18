package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/guestassets"
	"github.com/MisonL/pve-ci/internal/ledger"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/secrets"
)

// 同一 fullKey 并发到达：恰好一个 leader，其余 follower 拿到 leader runID。
func TestConcurrentSameIdentitySingleLeader(t *testing.T) {
	dir := t.TempDir()
	c := NewCoalesce(dir)
	const key = "fk-abc"
	results := make([]struct {
		role   string
		leader string
		err    error
	}, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			role, leader, err := c.Acquire(key, fmt.Sprintf("run-%d", i), FlagSet{})
			results[i].role, results[i].leader, results[i].err = role, leader, err
		}(i)
	}
	wg.Wait()
	leaders, followers := 0, 0
	var leaderRunID string
	for _, r := range results {
		if r.err != nil {
			t.Fatalf("err: %v", r.err)
		}
		switch r.role {
		case "leader":
			leaders++
		case "follower":
			followers++
			leaderRunID = r.leader
		}
	}
	if leaders != 1 || followers != 1 {
		t.Fatalf("leaders=%d followers=%d, want 1/1", leaders, followers)
	}
	if leaderRunID == "" || (leaderRunID != "run-0" && leaderRunID != "run-1") {
		t.Fatalf("follower must carry leader runID, got %q", leaderRunID)
	}
}

// flags 不一致的 follower 必须独立排队（不得混入同一 leader 结果）。
func TestFollowerFlagMismatchQueuesSeparately(t *testing.T) {
	dir := t.TempDir()
	c := NewCoalesce(dir)
	role, _, err := c.Acquire("fk-1", "run-a", FlagSet{KeepOnFailure: false})
	if err != nil || role != "leader" {
		t.Fatalf("first: %s %v", role, err)
	}
	role2, _, err := c.Acquire("fk-1", "run-b", FlagSet{KeepOnFailure: true})
	if err != nil {
		t.Fatal(err)
	}
	if role2 != "queued" {
		t.Fatalf("flag mismatch role = %s, want queued", role2)
	}
	// flags 一致 → follower
	role3, leader, err := c.Acquire("fk-1", "run-c", FlagSet{KeepOnFailure: false})
	if err != nil || role3 != "follower" || leader != "run-a" {
		t.Fatalf("role=%s leader=%s err=%v", role3, leader, err)
	}
}

// spare 消费：PVE 侧 --digest CAS 不符 → 弃用走冷启动；相符 → consumed 事件。
func TestSpareConsumeDigestMismatchFallsBackCold(t *testing.T) {
	key := testKey(t)
	ts := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	w := NewFakeWorld()
	w.VMs[903] = &fwVM{status: "running", protection: 0, desc: markerDesc(key, "spare", "s1", 903, ts)}
	w.Digests[903] = "dig-good"
	l, _, _ := newLedger(t)
	ok, err := ConsumeSpare(context.Background(), w, l, key, testConfig(), "run-1", 903, "dig-bad", "pve-ci run=run-1 tok=x ts=2")
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v, want cold-start fallback", ok, err)
	}
	if w.index("destroy") < 0 {
		t.Fatal("mismatched spare must be discarded (destroy)")
	}
	v, _ := l.View()
	if len(v.ReapEvents) != 0 && false {
		t.Fatal("noop")
	}
	if !hasEvent(l, ledger.TypeSpareDiscarded) {
		t.Fatal("spare_discarded event missing")
	}
	// 相符路径（第二个 world）
	key2 := testKey(t)
	w2 := NewFakeWorld()
	w2.VMs[903] = &fwVM{status: "running", protection: 0, desc: markerDesc(key2, "spare", "s1", 903, ts)}
	w2.Digests[903] = "dig-good"
	l2, _, _ := newLedger(t)
	ok2, err := ConsumeSpare(context.Background(), w2, l2, key2, testConfig(), "run-2", 903, "dig-good", "pve-ci run=run-2 tok=x ts=2")
	if err != nil || !ok2 {
		t.Fatalf("ok=%v err=%v, want consumed", ok2, err)
	}
	if !hasEvent(l2, ledger.TypeSpareConsumed) {
		t.Fatal("spare_consumed event missing")
	}
}

func hasEvent(l *ledger.Ledger, typ string) bool {
	evs, err := l.Events()
	if err != nil {
		return false
	}
	for _, e := range evs {
		if e.Type == typ {
			return true
		}
	}
	return false
}

func readGuestScript(name string) ([]byte, error) {
	return fs.ReadFile(guestassets.FS(), name)
}

// P2-3：spare 的配置指纹取自 /config（PVE 9 的 status/current 没有 digest）；
// 记空指纹会让消费端的 digest CAS 形同虚设。
func TestSpareProvisionRecordsConfigDigest(t *testing.T) {
	w := NewFakeWorld()
	w.Digests[903] = "dig-tpl"
	l, _, _ := newLedger(t)
	key, err := secrets.LoadOrCreate(t.TempDir() + "/k")
	if err != nil {
		t.Fatal(err)
	}
	if err := ProvisionSpare(context.Background(), w, l, key, 903, 899, time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	evs, _ := l.Events()
	for _, e := range evs {
		if e.Type != ledger.TypeSpareProvisioned {
			continue
		}
		if dg, _ := e.Data["configDigest"].(string); dg == "" {
			t.Fatal("spare_provisioned carries empty configDigest")
		}
		return
	}
	t.Fatal("spare_provisioned event missing")
}

// ProvisionSpare 是一次性短命令：写完事件即返回（无后台常驻写者）。
func TestSpareProvisionerExitsAfterWrite(t *testing.T) {
	w := NewFakeWorld()
	w.Digests[903] = "dig-tpl"
	l, _, _ := newLedger(t)
	key, err := secrets.LoadOrCreate(t.TempDir() + "/k")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- ProvisionSpare(context.Background(), w, l, key, 903, 899, time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ProvisionSpare: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ProvisionSpare must be a one-shot command (no background writer)")
	}
	if !hasEvent(l, ledger.TypeSpareProvisioned) {
		t.Fatal("spare_provisioned event missing")
	}
}

// watchdog 脚本契约：spare.flag 存在时只执行 24h 上限；lease 超 45m 关机；绝不 reboot。
func TestSpareFlagBlocksLeaseWatchdog(t *testing.T) {
	b, err := readGuestScript("watchdog.ps1")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, must := range []string{"spare.flag", "TotalHours -gt 24", "TotalMinutes -gt 45", "shutdown /s /t 0"} {
		if !bytes.Contains([]byte(s), []byte(must)) {
			t.Errorf("watchdog.ps1 missing %q", must)
		}
	}
	if bytes.Contains([]byte(s), []byte("Restart-Computer")) || bytes.Contains([]byte(s), []byte("shutdown /r")) {
		t.Error("watchdog must never reboot (fake CP hazard)")
	}
}

// m1：discard 归属复核接受 run+本 runID 标记，拒绝他人 run 标记。
func TestMarkerStillOursForms(t *testing.T) {
	key := testKey(t)
	ts := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	runCfg := "description: " + markerDesc(key, "run", "run-9", 903, ts) + "\n"
	accept := func(kind, id string) bool { return kind == "spare" || (kind == "run" && id == "run-9") }
	if !markerStillOurs(runCfg, key, 903, accept) {
		t.Fatal("own run marker must be accepted")
	}
	if markerStillOurs(runCfg, key, 903, func(kind, id string) bool { return kind == "spare" }) {
		t.Fatal("run marker must be rejected when only spare accepted")
	}
	other := "description: " + markerDesc(key, "run", "run-other", 903, ts) + "\n"
	if markerStillOurs(other, key, 903, accept) {
		t.Fatal("foreign run marker must be rejected")
	}
	if markerStillOurs("", key, 903, accept) {
		t.Fatal("empty config must be rejected")
	}
}

// consume 意图失败时不得对 spare 做任何 PVE 写。
func TestSpareConsumeIntentGate(t *testing.T) {
	l, _, _ := newLedger(t)
	k := testKey(t)
	f := pvetransport.NewFake()
	if _, err := ConsumeSpare(context.Background(), f, l, k, testConfig(), testRunID, 950,
		strings.Repeat("a", 40), "pve-ci run="+testRunID, failingJournal{typ: "spare_consume_issued"}); err == nil {
		t.Fatal("failed consume intent must abort")
	}
	if len(f.Calls) != 0 {
		t.Fatalf("no transport calls expected, got %d", len(f.Calls))
	}
}

// provision 意图失败时不得 clone spare。
func TestSpareProvisionIntentGate(t *testing.T) {
	l, _, _ := newLedger(t)
	k := testKey(t)
	w := NewFakeWorld()
	if err := ProvisionSpare(context.Background(), w, l, k, 950, 899, repoTNow(),
		failingJournal{typ: "spare_provision_issued"}); err == nil {
		t.Fatal("failed provision intent must abort")
	}
	if w.index("clone") >= 0 {
		t.Fatalf("clone must not run: %v", w.Calls)
	}
}

// 弃用 spare 也要核卷残留：destroy 报成功但存储上仍有 vm-<vmid>-disk-* 时，
// 不得记 spare_discarded/destroyed（那会释放预留，孤儿卷从此无人认领）。
func TestSpareDiscardRequiresResidueProof(t *testing.T) {
	key := testKey(t)
	ts := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	w := NewFakeWorld()
	w.VMs[903] = &fwVM{status: "running", protection: 0, desc: markerDesc(key, "spare", "s1", 903, ts)}
	w.Digests[903] = "dig-good"
	w.KeepResidue = true
	w.Storage["local-lvm:vm-903-disk-0"] = true
	l, _, _ := newLedger(t)
	ok, err := ConsumeSpare(context.Background(), w, l, key, testConfig(), "run-1", 903, "dig-bad", "pve-ci run=run-1 tok=x ts=2")
	if err != nil {
		t.Fatalf("unproven discard must fall back to cold start without aborting: %v", err)
	}
	if ok {
		t.Fatal("mismatched spare must not be consumed")
	}
	if hasEvent(l, ledger.TypeSpareDiscarded) || hasEvent(l, ledger.TypeDestroyed) {
		t.Fatal("residue must block discarded/destroyed bookkeeping")
	}
	if !hasEvent(l, ledger.TypeUnknownOp) {
		t.Fatal("unproven discard must be recorded as unknown_op")
	}
	// 对照：无残留时正常记 discarded/destroyed
	w2 := NewFakeWorld()
	w2.VMs[903] = &fwVM{status: "running", protection: 0, desc: markerDesc(key, "spare", "s1", 903, ts)}
	w2.Digests[903] = "dig-good"
	w2.Storage["local-lvm:vm-903-disk-0"] = true
	l2, _, _ := newLedger(t)
	if _, err := ConsumeSpare(context.Background(), w2, l2, key, testConfig(), "run-2", 903, "dig-bad", "pve-ci run=run-2 tok=x ts=2"); err != nil {
		t.Fatalf("clean discard: %v", err)
	}
	if !hasEvent(l2, ledger.TypeSpareDiscarded) || !hasEvent(l2, ledger.TypeDestroyed) {
		t.Fatal("verified discard must record spare_discarded + destroyed")
	}
}

// 弃用的记账事件写不进账本时不得吞掉：调用方必须看见错误（预留状态未知）。
func TestSpareDiscardAppendFailureIsNotSwallowed(t *testing.T) {
	key := testKey(t)
	ts := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	w := NewFakeWorld()
	w.VMs[903] = &fwVM{status: "running", protection: 0, desc: markerDesc(key, "spare", "s1", 903, ts)}
	w.Digests[903] = "dig-good"
	w.Storage["local-lvm:vm-903-disk-0"] = true
	l, _, _ := newLedger(t)
	j := &recJournal{}
	if cerr := l.Close(); cerr != nil { // 意图走 journal，之后的直接 Append 一律失败
		t.Fatal(cerr)
	}
	ok, err := ConsumeSpare(context.Background(), w, l, key, testConfig(), "run-3", 903, "dig-bad", "pve-ci run=run-3 tok=x ts=2", j)
	if err == nil {
		t.Fatal("spare_discarded append failure must surface")
	}
	if ok {
		t.Fatal("must not claim consumed")
	}
}
