package pipeline

import (
	"strings"
	"testing"
)

func TestWaterGateGrading(t *testing.T) {
	cases := []struct {
		pct  string
		want string // ok | warn | refuse | stop
	}{
		{"15,1", "ok"},
		{"70,1", "warn"},
		{"79,49", "warn"},
		{"80,1", "refuse"},
		{"89,1", "refuse"},
		{"90,1", "stop"},
		{"95,60", "stop"},         // meta 超限并入 stop 语义（均禁止本轮）
		{"  21.40  1.27  ", "ok"}, // PVE 9.3.1 实测：空格分列、前后留白
		{"  82.00  1.50  ", "refuse"},
	}
	for _, tc := range cases {
		state, _ := waterState(tc.pct, 70, 80, 90, 50)
		if state != tc.want {
			t.Errorf("waterState(%q) = %s, want %s", tc.pct, state, tc.want)
		}
	}
}

// 80% 水位：infra 失败后不得重试（停止新建 VM）。
func TestWater80BlocksRetry(t *testing.T) {
	fx := newRunFx(t)
	fx.w.PingFail = true
	fx.w.WaterPct = "81.0,1.0"
	v, code := fx.run(t, RunOptions{})
	if code != 20 {
		t.Fatalf("code=%d", code)
	}
	if len(v.Attempts) != 1 {
		t.Fatalf("attempts=%d, want 1 (80%% blocks new VMs incl. retry)", len(v.Attempts))
	}
}

// 90% 水位：本轮开始即中止，绝不 clone。
func TestWater90AbortsRun(t *testing.T) {
	fx := newRunFx(t)
	fx.w.WaterPct = "91.0,1.0"
	v, code := fx.run(t, RunOptions{})
	if code != 20 || v.Status == "passed" {
		t.Fatalf("code=%d status=%s", code, v.Status)
	}
	if fx.w.index("clone") >= 0 {
		t.Fatal("90% must abort before any clone")
	}
	if v.FailureClass == nil || !strings.Contains(*v.FailureClass, "infra") {
		t.Fatalf("class=%v", v.FailureClass)
	}
}
