package runner

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/ciproj"
	"github.com/MisonL/pve-ci/internal/config"
	"github.com/MisonL/pve-ci/internal/pvetransport"
	"github.com/MisonL/pve-ci/internal/verdict"
)

func TestRunnerConfigInvalidDoesNotTouchInfra(t *testing.T) {
	r := New(Deps{Emit: io.Discard})
	res, err := r.Run(context.Background(), Request{RunID: "20261216T010203-demo-abcd", CIConfig: []byte(`{"schemaVersion":1}`)})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Verdict.FailureClass == nil || *res.Verdict.FailureClass != verdict.FCConfigInvalid {
		t.Fatalf("class = %v", res.Verdict.FailureClass)
	}
}

// 一期强制 WarmSpare=0：ci.json 里写了也不生效（无 spare 池，冷启动可预测）。
func TestPhase1ForcesNoWarmSpare(t *testing.T) {
	ci := &ciproj.Project{}
	ci.Policy.Reuse.WarmSpare = 3
	applyPhase1Policy(ci)
	if ci.Policy.Reuse.WarmSpare != 0 {
		t.Fatalf("warmSpare = %d, want 0", ci.Policy.Reuse.WarmSpare)
	}
}

// 身份摘要必须用服务端记录的快照内容 sha（与 pre_key 同源），不能重算 tar 的 sha。
func TestIdentityUsesProvidedContentSHA(t *testing.T) {
	tr := pvetransport.NewFake().
		On("QmConfig", []byte("name: tpl\n"), nil).
		On("PveshGet", []byte(`{"pveversion":"9.3.1"}`), nil)
	cfg := &config.Config{}
	cfg.VMID.Template = 899
	r := New(Deps{T: tr, Cfg: cfg})
	// SourceTar 故意指向不存在的文件：给了 ContentSHA 就不该去读 tar。
	in, err := r.identityInputs(context.Background(), nil, Request{
		RunID: "20261216T010101-demo-abcd", ContentSHA: "content-sha-abc",
		SourceTar: filepath.Join(t.TempDir(), "missing.tar"),
	})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	if in.WorktreeSnapshot != "content-sha-abc" {
		t.Fatalf("snapshot = %q, want server content sha", in.WorktreeSnapshot)
	}
}

// run 账本是临时物：cleanup 之后文件必须消失，不能落在状态卷里越积越多。
func TestTempLedgerCleanupRemovesFile(t *testing.T) {
	l, cleanup, err := openTempLedger("20261216T010101-demo-abcd", clockFn(func() time.Time { return time.Unix(1781000000, 0) }))
	if err != nil {
		t.Fatal(err)
	}
	if l == nil {
		t.Fatal("ledger nil")
	}
	pattern := filepath.Join(os.TempDir(), "pve-ci-run-*", "runner-20261216T010101-demo-abcd.jsonl")
	before, err := filepath.Glob(pattern)
	if err != nil || len(before) == 0 {
		t.Fatalf("ledger file not created: %v %v", before, err)
	}
	cleanup()
	after, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range after {
		if strings.HasSuffix(m, "runner-20261216T010101-demo-abcd.jsonl") {
			t.Fatalf("ledger left behind: %s", m)
		}
	}
}
