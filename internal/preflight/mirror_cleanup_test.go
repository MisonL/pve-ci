package preflight

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/pvetransport"
)

// hungGet 模拟「put 落成了、get 卡住到预算耗尽」的宿主。
type hungGet struct {
	pvetransport.Transport
	deleteCtxErr error
	deletes      int
}

func (h *hungGet) LogMirrorPut(context.Context, string, []byte) error { return nil }

func (h *hungGet) LogMirrorGet(ctx context.Context, _ string) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (h *hungGet) LogMirrorProbeDelete(ctx context.Context, _ string) ([]byte, error) {
	h.deletes++
	h.deleteCtxErr = ctx.Err()
	return []byte("GONE\n"), nil
}

// 探针预算耗尽（或调用方取消）之后，探针文件仍必须被删掉：
// 否则每次超时都在镜像根留一个 ci-log-probe-*.jsonl，永远没人回收。
func TestLogMirrorProbeCleansUpAfterContextDeadline(t *testing.T) {
	h := &hungGet{}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	it := CheckLogMirror(ctx, h, testConfig(), false)
	if it.State != "fail" {
		t.Fatalf("hung readback must fail the probe: %+v", it)
	}
	if h.deletes != 1 {
		t.Fatalf("probe file must be deleted even after the probe context died, deletes=%d", h.deletes)
	}
	if h.deleteCtxErr != nil {
		t.Fatalf("cleanup must not run on the expired probe context: %v", h.deleteCtxErr)
	}
}

// 结果值约定：Item.State 只会是 ok/fail/skipped，调用方不需要额外的空值兜底。
func TestLogMirrorAlwaysSetsState(t *testing.T) {
	f := pvetransport.NewFake().On("LogMirrorPut", nil, errors.New("mount missing"))
	if it := CheckLogMirror(context.Background(), f, testConfig(), false); it.State == "" {
		t.Fatal("failure path must set State")
	}
	if it := CheckLogMirror(context.Background(), pvetransport.NewFake(), testConfig(), true); it.State == "" {
		t.Fatal("offline-safe path must set State")
	}
}
