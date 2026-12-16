package pipeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/assert"
	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/guestassets"
	"github.com/MisonL/pve-ci/internal/staging"
)

// P2-1：ready spare 必须被 run 消费（不冷克隆），verdict.vm.spare=true。
func TestSpareConsumedOnRun(t *testing.T) {
	fx := newRunFx(t)
	// 预建 spare：world 903 就绪，账本有 provisioned 事件与 vmid 预留
	if err := ProvisionSpare(context.Background(), fx.w, fx.l, fx.hmacKey, 903, 899, fx.clk.Now()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	fx.w.VMs[903].status = "running" // digest 由 ProvisionSpare 记录，与 world 保持一致
	// 修正 provisioned 事件的 configDigest：重新读 world digest 不可得，直接改由消费侧以 status/current 为准
	v, code := fx.run(t, RunOptions{})
	if code != 0 {
		t.Fatalf("code=%d steps=%+v", code, v.Steps)
	}
	if !v.VM.Spare {
		t.Fatalf("vm.spare = false, want consumed spare (cold clone happened)")
	}
	if fx.w.index("spare-consume") < 0 {
		t.Fatal("digest CAS consume not attempted")
	}
}

// P2-6：recordProbe 结果必须进 verdict.probe（证据，不参与判定）。
func TestProbeRecordedInVerdict(t *testing.T) {
	fx := newRunFx(t)
	base := fx.d.StepRunner
	fx.d.StepRunner = func(ctx context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
		o, err := base(ctx, vmid, st, wt)
		if st.Assert != nil && st.Assert.RecordProbe != "" {
			if o.Files == nil {
				o.Files = map[string][]byte{}
			}
			o.Files["probe:"+st.Assert.RecordProbe] = []byte(`{"endpoint":"x","ok":true}`)
		}
		return o, err
	}
	v, code := fx.run(t, RunOptions{})
	if code != 0 {
		t.Fatalf("code=%d", code)
	}
	if v.Probe == nil || v.Probe["ok"] != true {
		t.Fatalf("probe = %+v, want {ok:true}", v.Probe)
	}
}

// P2-6：`Set-Content -Encoding UTF8`（PS 5.1）写出的证据带 BOM；probe 也要能解析。
func TestProbeJSONToleratesBOM(t *testing.T) {
	fx := newRunFx(t)
	base := fx.d.StepRunner
	fx.d.StepRunner = func(ctx context.Context, vmid int, st ciproj.StepSpec, wt assert.Witness) (StepOutcome, error) {
		o, err := base(ctx, vmid, st, wt)
		if st.Assert != nil && st.Assert.RecordProbe != "" {
			if o.Files == nil {
				o.Files = map[string][]byte{}
			}
			o.Files["probe:"+st.Assert.RecordProbe] = append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"endpoint":"x","ok":false}`)...)
		}
		return o, err
	}
	v, code := fx.run(t, RunOptions{})
	if code != 0 {
		t.Fatalf("code=%d", code)
	}
	if v.Probe == nil || v.Probe["endpoint"] != "x" {
		t.Fatalf("probe = %+v, want parsed from BOM-prefixed json", v.Probe)
	}
}

// P3-7：本地 ISO 临时文件与 staging 目录在 run 结束后清理。
func TestLocalISOCleanedUp(t *testing.T) {
	fx := newRunFx(t)
	tmpISO := filepath.Join(t.TempDir(), "ci-"+fx.d.RunID+".iso")
	tmpDir := t.TempDir()
	if err := os.WriteFile(tmpISO, []byte("iso"), 0o600); err != nil {
		t.Fatal(err)
	}
	fx.d.ISOBuild = func(req staging.BuildRequest) (staging.ISOInfo, error) {
		return staging.ISOInfo{Path: tmpISO, SHA256: fx.w.ISOSha, Size: 3, TempDir: tmpDir}, nil
	}
	if _, code := fx.run(t, RunOptions{}); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if _, err := os.Stat(tmpISO); !os.IsNotExist(err) {
		t.Fatal("local iso not cleaned")
	}
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Fatal("staging temp dir not cleaned")
	}
}

// P3-6：Template 字段与 step 时长应被填充。
func TestVerdictTemplateFields(t *testing.T) {
	fx := newRunFx(t)
	v, code := fx.run(t, RunOptions{})
	if code != 0 {
		t.Fatalf("code=%d", code)
	}
	if v.Template.VMID != 899 || v.Template.Digest == "" {
		t.Fatalf("template = %+v", v.Template)
	}
	for _, st := range v.Steps {
		if st.Log == "" {
			t.Fatalf("step %s missing log path", st.ID)
		}
	}
}

var _ = json.Marshal
var _ = guestassets.FS
var _ = time.Now
