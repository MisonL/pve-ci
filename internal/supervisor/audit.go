// audit：检测补偿——把 PVE 上的 SSH 会话时间线与账本轮次窗口对账，
// 不落在任何 run 窗口（±2 分钟余量）里的 root 会话即告警（v1 审计补偿机制沿用，v3 §25.4 审计）。
package supervisor

import (
	"fmt"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/ledger"
)

// ParseJournalTimestamp 兼容 journalctl short-iso（+0800 无冒号）与 RFC3339。
func ParseJournalTimestamp(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05-0700"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

type Session struct {
	Begin time.Time `json:"begin"`
	End   time.Time `json:"end"`
	Who   string    `json:"who"`
}

type Finding struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// RunAudit 返回账本外的 root 会话清单。
func RunAudit(sessions []Session, events []ledger.Event) ([]Finding, error) {
	type window struct {
		runID      string
		start, end time.Time
		open       bool
	}
	byRun := map[string]*window{}
	var windows []*window
	for i := range events {
		ev := &events[i]
		if ev.RunID == "" {
			continue
		}
		w, ok := byRun[ev.RunID]
		if !ok {
			w = &window{runID: ev.RunID, start: ev.TS, open: true}
			byRun[ev.RunID] = w
			windows = append(windows, w)
		}
		if ev.Type == ledger.TypeVerdictFinal || ev.Type == ledger.TypeLost {
			w.end = ev.TS
			if w.end.Before(w.start) {
				// 时钟偏移造出的倒序窗口永远覆盖不到任何会话：归一到零宽（+margin 仍覆盖）。
				w.end = w.start
			}
			w.open = false
		}
	}
	margin := 2 * time.Minute
	findings := []Finding{}
	for _, s := range sessions {
		covered := false
		for _, w := range windows {
			end := w.end
			if w.open {
				end = s.End
			}
			if !s.End.Before(w.start.Add(-margin)) && !s.Begin.After(end.Add(margin)) {
				covered = true
				break
			}
		}
		if !covered {
			findings = append(findings, Finding{Kind: "unledgered-root-session",
				Detail: fmt.Sprintf("%s %s..%s", s.Who, s.Begin.Format(time.RFC3339), s.End.Format(time.RFC3339))})
		}
	}
	return findings, nil
}
