package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/assert"
	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/verdict"
)

// P1-2：PS 5.1 写日志带 UTF-8 BOM——见证首行必须能剥 BOM 解析。
func TestWitnessHeaderToleratesBOM(t *testing.T) {
	var spec assert.AssertSpec
	spec.AppLogContains = []string{"校验通过"}
	appLog := append([]byte{0xEF, 0xBB, 0xBF}, []byte("nonce-new step=s seq=1 machine=GUID-1 boot=B-1\n校验通过")...)
	res, err := assert.Run(spec, assert.LogSet{AppLog: appLog}, assert.Witness{Nonce: "nonce-new", MachineGUID: "GUID-1", BootID: "B-1"})
	if err != nil || len(res.Failed) != 0 {
		t.Fatalf("BOM witness: err=%v res=%+v", err, res)
	}
}

// P1-3：ISO 必须真删（三验证）；删除失败不得报 isoDeleted:true。
func TestISORemovedOnTeardown(t *testing.T) {
	fx := newRunFx(t)
	v, code := fx.run(t, RunOptions{})
	if code != 0 {
		t.Fatalf("code=%d", code)
	}
	if fx.w.index("iso-delete") < 0 {
		t.Fatal("teardown must delete the staging ISO")
	}
	if !v.Cleanup.ISODeleted || !v.Cleanup.Destroyed {
		t.Fatalf("cleanup = %+v", v.Cleanup)
	}
	fx2 := newRunFx(t)
	fx2.w.ISODeleteStuck = true
	v2, code2 := fx2.run(t, RunOptions{})
	if v2.Status == verdict.StatusPassed || code2 == 0 {
		t.Fatalf("ISO delete failure must not be green: status=%s code=%d", v2.Status, code2)
	}
	if v2.Cleanup.ISODeleted {
		t.Fatal("isoDeleted must stay false when delete unverified")
	}
}

// P1-4：缓存 record→lookup 往返（同 identity 第二轮必须 no_change）。
func TestCacheRoundTrip(t *testing.T) {
	fx := newRunFx(t)
	if _, code := fx.run(t, RunOptions{}); code != 0 {
		t.Fatalf("first run code=%d", code)
	}
	fx2 := newRunFxWithCache(t, fx.cachePath)
	v2, code2 := fx2.run(t, RunOptions{})
	if code2 != 5 || v2.Status != verdict.StatusNoChange {
		t.Fatalf("roundtrip: code=%d status=%s evidence=%s", code2, v2.Status, v2.Evidence)
	}
	if fx2.w.index("clone") >= 0 {
		t.Fatal("no_change must not clone")
	}
}

// P1-4b：失败 tombstone 必须压住旧绿。
func TestFailureTombstoneBlocksOldGreen(t *testing.T) {
	fx := newRunFx(t)
	if _, code := fx.run(t, RunOptions{}); code != 0 {
		t.Fatalf("green run code=%d", code)
	}
	cachePath := fx.cachePath

	fx2 := newRunFxWithCache(t, cachePath)
	failStep := func(ctx context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
		if st.ID == "selftest" {
			hdr := wt.Nonce + " step=" + st.ID + " seq=1 machine=" + wt.MachineGUID + " boot=" + wt.BootID + "\n"
			return StepOutcome{ExitCode: 1, Stdout: []byte(hdr)}, nil
		}
		return fx2.baseRunner(ctx, vmid, st, wt)
	}
	fx2.d.StepRunner = failStep
	// 失败必须来自真实运行：--force 绕过旧绿，让新红成为最新记录
	if _, code := fx2.run(t, RunOptions{Force: true}); code != 10 {
		t.Fatalf("failed run code=%d", code)
	}

	fx3 := newRunFxWithCache(t, cachePath)
	if _, code3 := fx3.run(t, RunOptions{}); code3 == 5 {
		t.Fatal("newer failure tombstone must force a real run")
	}
	if fx3.w.index("clone") < 0 {
		t.Fatal("tombstoned identity must cold-start")
	}
}

// P1-5：run VM description 必须是可回收的真 HMAC+ts 标记。
func TestRunVMMarkerReapable(t *testing.T) {
	fx := newRunFx(t)
	if _, code := fx.run(t, RunOptions{}); code != 0 {
		t.Fatalf("code=%d", code)
	}
	desc := fx.w.LastCloneDesc
	if desc == "" {
		t.Fatal("no clone description captured")
	}
	view, _ := fx.l.View()
	acts := ReapPlan(ReapInput{VMs: []VMInfo{{VMID: fx.w.LastCloneVMID, Description: desc}}, View: view,
		Now: fx.clk.Now().Add(time.Hour), Key: fx.hmacKey, SpareMaxAge: 24 * time.Hour})
	destroyOK := false
	for _, a := range acts {
		if a.Class == "destroy" {
			destroyOK = true
		}
	}
	if !destroyOK {
		t.Fatalf("reap must accept run marker: acts=%+v desc=%q", acts, desc)
	}
}

// P1-6：归档必须真实落盘并封存。
func TestArchiveSealedWithSteps(t *testing.T) {
	fx := newRunFx(t)
	v, code := fx.run(t, RunOptions{})
	if code != 0 {
		t.Fatalf("code=%d", code)
	}
	dir := fx.artifactDir(v)
	if !archive.Sealed(dir) {
		t.Fatalf("archive %s not sealed (v.Archive=%q)", dir, v.Archive)
	}
	b, err := archive.ReadSealed(dir, "steps/selftest.log")
	if err != nil || len(b) == 0 {
		t.Fatalf("steps log missing in archive: err=%v", err)
	}
}

// P1-7：证据镜像必须携带内容。
func TestMirrorCarriesContent(t *testing.T) {
	fx := newRunFx(t)
	if _, code := fx.run(t, RunOptions{}); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if len(fx.w.MirrorPayload) < 20 || !strings.Contains(fx.w.MirrorPayload, "run_created") {
		t.Fatalf("mirror payload must carry ledger content, got %q", fx.w.MirrorPayload)
	}
}
