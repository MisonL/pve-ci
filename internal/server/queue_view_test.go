package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// 队列状态必须能在不改代码、不翻库的情况下看到：一期是串行 lane（maxParallel=1），
// 「排了几条、队首是谁、我排第几」直接决定要不要等。此前这些只在 SQLite 里，
// 事故那两天的两条 queue_refused 是靠 audit 翻出来的，不是看出来的。

func TestCapacityExposesQueueOverview(t *testing.T) {
	fx := newServerFx(t)
	fx.seedPair("p1", "tar-q1", "cfg-q1")
	fx.seedPair("p2", "tar-q2", "cfg-q2")
	b1 := fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q}`, testSHA("tar-q1"), testSHA("cfg-q1"))
	if rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-q-1", b1); rec.Code != http.StatusAccepted {
		t.Fatalf("submit 1 = %d %s", rec.Code, rec.Body.String())
	}
	b2 := fmt.Sprintf(`{"project":"p2","tarSha":%q,"configSha":%q,"priority":6}`, testSHA("tar-q2"), testSHA("cfg-q2"))
	if rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-q-2", b2); rec.Code != http.StatusAccepted {
		t.Fatalf("submit 2 = %d %s", rec.Code, rec.Body.String())
	}
	rec := fx.do("GET", "/v1/capacity", "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("capacity = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"queue"`, `"depth":2`, `"headProject":"p2"`, `"byProject"`} {
		if !strings.Contains(body, want) {
			t.Errorf("capacity body missing %s: %s", want, body)
		}
	}
}

// run get 对排队中的 run 要给排位与队列长度——提交者最想知道的就是「我还要等多久」。
func TestGetRunShowsQueuePositionForQueuedRun(t *testing.T) {
	fx := newServerFx(t)
	fx.seedPair("p1", "tar-h", "cfg-h")
	fx.seedPair("p1", "tar-l", "cfg-l")
	head := fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q,"priority":8}`, testSHA("tar-h"), testSHA("cfg-h"))
	recH := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-pos-h", head)
	low := fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q}`, testSHA("tar-l"), testSHA("cfg-l"))
	recL := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-pos-l", low)
	if recH.Code != http.StatusAccepted || recL.Code != http.StatusAccepted {
		t.Fatalf("submits = %d/%d", recH.Code, recL.Code)
	}
	idH, idL := runIDOf(recH), runIDOf(recL)

	for id, wantPos := range map[string]string{
		idH: `"queuePosition":1`,
		idL: `"queuePosition":2`,
	} {
		rec := fx.do("GET", "/v1/runs/"+id, "", fx.adminPAT(), "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("get %s = %d", id, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), wantPos) {
			t.Errorf("get %s body = %s, want %s", id, rec.Body.String(), wantPos)
		}
		if !strings.Contains(rec.Body.String(), `"queueDepth":2`) {
			t.Errorf("get %s body = %s, want queueDepth 2", id, rec.Body.String())
		}
	}
	// 提交的优先级要能读回来，否则「我设的到底生效没」只能翻库。
	rec := fx.do("GET", "/v1/runs/"+idH, "", fx.adminPAT(), "", "")
	if !strings.Contains(rec.Body.String(), `"priority":8`) {
		t.Errorf("run summary must carry priority: %s", rec.Body.String())
	}
}

// 终态 run 不该带排位字段：给它一个 0 会被读成「排在第 0 位」。
func TestGetRunOmitsQueuePositionWhenNotQueued(t *testing.T) {
	fx := newServerFx(t)
	run := fx.seedRun("p1", "20261216T010101-p1-quit", "done")
	rec := fx.do("GET", "/v1/runs/"+run.ID, "", fx.adminPAT(), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "queuePosition") {
		t.Errorf("finished run must not advertise a queue position: %s", rec.Body.String())
	}
}

// 非组织管理员只能看到自己可读项目的队列——跨项目默认不可见（spec §12.1）。
func TestCapacityQueueRestrictedForNonAdmin(t *testing.T) {
	fx := newServerFx(t)
	fx.seedPair("p1", "tar-a1", "cfg-a1")
	fx.seedPair("p2", "tar-a2", "cfg-a2")
	b1 := fmt.Sprintf(`{"project":"p1","tarSha":%q,"configSha":%q}`, testSHA("tar-a1"), testSHA("cfg-a1"))
	b2 := fmt.Sprintf(`{"project":"p2","tarSha":%q,"configSha":%q}`, testSHA("tar-a2"), testSHA("cfg-a2"))
	if rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-vis-1", b1); rec.Code != http.StatusAccepted {
		t.Fatalf("submit p1 = %d %s", rec.Code, rec.Body.String())
	}
	if rec := fx.do("POST", "/v1/runs", "", fx.adminPAT(), "k-vis-2", b2); rec.Code != http.StatusAccepted {
		t.Fatalf("submit p2 = %d %s", rec.Code, rec.Body.String())
	}
	runnerPAT := fx.patFor("p1", "runner") // p1 的 runner，看不到 p2
	rec := fx.do("GET", "/v1/capacity", "", runnerPAT, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("runner capacity = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// depth 是全集群口径（与 run get 的 queueDepth 同式），自己的条数看 yourDepth；
	// 别人的项目名不得出现在响应里（byProject 与 head* 都按可见性裁剪）。
	if !strings.Contains(body, `"depth":2`) || !strings.Contains(body, `"yourDepth":1`) {
		t.Errorf("runner must see cluster depth 2 and own depth 1: %s", body)
	}
	if strings.Contains(body, "p2") {
		t.Errorf("runner response must not name other projects: %s", body)
	}
}
