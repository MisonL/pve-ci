package server

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/store"
)

// 调度公式里有 priority 这一项（eff = priority + 已排队小时，上限 10），但服务端提交路径
// 从来没给它喂过值：submitBody 没有该字段、CLI 没有该旗标，所以生产上每条 run 都是 0，
// 「事故排查排在 nightly 前面」只能等 aging 一小时一小时磨。这里补上入口，上限与公式的
// 封顶一致（0-10），超出即 422，别让人以为填 100 就能插到队首。

func (fx *serverFx) seedPair(project, tarSeed, cfgSeed string) {
	fx.t.Helper()
	ctx := context.Background()
	if err := fx.st.PutSnapshot(ctx, store.SnapshotRow{
		Project: project, TarSHA: testSHA(tarSeed), ContentSHA: "content-" + tarSeed,
		Actor: fx.adminID, CreatedAt: time.Now(),
	}); err != nil {
		fx.t.Fatal(err)
	}
	if err := fx.st.PutCIConfig(ctx, project, testSHA(cfgSeed), "2", []byte(`{"schemaVersion":2}`)); err != nil {
		fx.t.Fatal(err)
	}
}

func TestSubmitRunAcceptsPriority(t *testing.T) {
	fx := newServerFx(t)
	fx.seedPair("p1", "tar-p", "cfg-p")
	body := fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q,"priority":7}`,
		testSHA("tar-p"), testSHA("cfg-p"))
	rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-prio-7", body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("submit with priority = %d %s, want 202", rec.Code, rec.Body.String())
	}
	id := runIDOf(rec)
	if id == "" {
		t.Fatalf("response must carry runId: %s", rec.Body.String())
	}
	run, err := fx.st.GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Priority != 7 {
		t.Fatalf("stored priority = %d, want 7", run.Priority)
	}
}

// 缺省必须还是 0：老客户端不传这个字段，行为与今天完全一致。
func TestSubmitRunPriorityDefaultsToZero(t *testing.T) {
	fx := newServerFx(t)
	rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-prio-default", fx.submitBody(false))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("submit without priority = %d %s, want 202", rec.Code, rec.Body.String())
	}
	run, err := fx.st.GetRun(context.Background(), runIDOf(rec))
	if err != nil {
		t.Fatal(err)
	}
	if run.Priority != 0 {
		t.Fatalf("default priority = %d, want 0", run.Priority)
	}
}

// 越界与负数按 422 明说，不静默截断：截断会让提交者以为拿到了最高优先级。
func TestSubmitRunRejectsOutOfRangePriority(t *testing.T) {
	for _, tc := range []struct{ name, priority string }{
		{"above-cap", "11"},
		{"negative", "-1"},
		{"not-a-number", `"high"`},
		{"float", "1.5"},
	} {
		fx := newServerFx(t)
		body := fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q,"priority":%s}`,
			testSHA("tar1"), testSHA("cfg1"), tc.priority)
		rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-prio-"+tc.name, body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: status = %d %s, want 422", tc.name, rec.Code, rec.Body.String())
		}
	}
}

// 优先级必须真的改变队首顺序——否则这个字段只是被存下来而已。
func TestHigherPriorityRunQueuesAhead(t *testing.T) {
	fx := newServerFx(t)
	fx.seedPair("p1", "tar-low", "cfg-low")
	fx.seedPair("p1", "tar-high", "cfg-high")
	low := fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q}`, testSHA("tar-low"), testSHA("cfg-low"))
	if rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-ord-low", low); rec.Code != http.StatusAccepted {
		t.Fatalf("low submit = %d %s", rec.Code, rec.Body.String())
	}
	high := fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q,"priority":9}`, testSHA("tar-high"), testSHA("cfg-high"))
	if rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-ord-high", high); rec.Code != http.StatusAccepted {
		t.Fatalf("high submit = %d %s", rec.Code, rec.Body.String())
	}
	// 两条都还在排队：队首应是后提交的高优先级那条，而不是先来先服务。
	head, err := fx.st.NextQueued(context.Background(), "c1", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if head.Priority != 9 {
		t.Fatalf("queue head priority = %d, want 9（priority 必须影响选取）", head.Priority)
	}
}
