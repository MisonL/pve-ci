package ledger

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/clock"
)

// 超过 scanner 缓冲上限的行让 Scanner 报 ErrTooLong。此前 scan 不查 sc.Err()：
// Open 静默截断（lastSeq 只到截断点），之后 Append 会复用已存在的 seq，
// View 也会把后续事件整段丢掉。
func TestOpenFailsOnOversizedLineInsteadOfTruncating(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	big := strings.Repeat("x", 9<<20)
	line := `{"seq":1,"type":"run_created","runId":"r1","ownerEpoch":1,"data":{"blob":"` + big + `"}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, nil, clock.System()); err == nil {
		t.Fatal("oversized line must fail Open, not truncate silently")
	}
}

// 改一行历史数据必须被识别：每条新事件都带上一行的哈希（prev），读路径校验链。
func TestHashChainDetectsTamperedEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := Open(path, nil, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Event{Type: TypeRunCreated, RunID: "r1", Data: map[string]any{"a": "1"}}); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Event{Type: TypeBuildStarted, RunID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(b), `"a":"1"`, `"a":"9"`, 1)
	if tampered == string(b) {
		t.Fatal("tamper step did not change the ledger")
	}
	if err := os.WriteFile(path, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, nil, clock.System()); err == nil {
		t.Fatal("tampered ledger must fail chain verification")
	}
}

// seq 由进程内分配：两个写者（或文件被手工拼接）能写出重复 seq。
// 读路径必须拒绝，此前重复 seq 被照单全收，View 里后一条静默覆盖前一条。
func TestScanRejectsNonMonotonicSeq(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	content := `{"seq":1,"type":"run_created","runId":"r1","ownerEpoch":1}
{"seq":1,"type":"build_started","runId":"r1","ownerEpoch":1}
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, nil, clock.System()); err == nil {
		t.Fatal("duplicate seq must be rejected")
	}
	if err := os.WriteFile(path, []byte(`{"seq":3,"type":"run_created","runId":"r1","ownerEpoch":1}
{"seq":2,"type":"build_started","runId":"r1","ownerEpoch":1}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, nil, clock.System()); err == nil {
		t.Fatal("decreasing seq must be rejected")
	}
}

// 旧文件（无 prev 链）仍可读；新写入从追加点开始接链，之后篡改可被识别。
func TestLegacyLedgerStaysReadableAndChainsOnAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	legacy := `{"seq":1,"type":"run_created","runId":"r1","ownerEpoch":1,"data":{"a":"1"}}
{"seq":2,"type":"build_started","runId":"r1","ownerEpoch":1}
`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Open(path, nil, clock.System())
	if err != nil {
		t.Fatalf("legacy ledger must stay readable: %v", err)
	}
	if err := l.Append(Event{Type: TypeBuildDone, RunID: "r1"}); err != nil {
		t.Fatalf("append to legacy ledger: %v", err)
	}
	if err := l.Append(Event{Type: TypeVerdictFinal, RunID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, nil, clock.System()); err != nil {
		t.Fatalf("chained extension must verify: %v", err)
	}
	b, _ := os.ReadFile(path)
	// 链从追加点开始：第一条带链事件链接的是它前面那一行（旧的 build_started 行）。
	tampered := strings.Replace(string(b), `"type":"build_started"`, `"type":"build_done"`, 1)
	if tampered == string(b) {
		t.Fatal("tamper step did not change the ledger")
	}
	if err := os.WriteFile(path, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, nil, clock.System()); err == nil {
		t.Fatal("tampering with a line that is linked by a later chained event must be detected")
	}
}

// 损坏的尾行（崩溃半行）不破坏链：后续追加照常可读。
func TestTornTailDoesNotBreakChain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := Open(path, nil, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Event{Type: TypeRunCreated, RunID: "r1"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"seq":9,"type":"verdict_fi`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := l.Append(Event{Type: TypeBuildStarted, RunID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, nil, clock.System())
	if err != nil {
		t.Fatalf("torn tail must not break reopen: %v", err)
	}
	evs, err := reopened.Events()
	if err != nil || len(evs) != 2 {
		t.Fatalf("events = %d, %v (want 2)", len(evs), err)
	}
}

// 链尾锚点：最后一条事件被改写或截掉都要能被发现（纯哈希链只能保证中间行）。
func TestHeadAnchorDetectsTailTamperAndTruncation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := Open(path, nil, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := l.Append(Event{Type: TypeRunCreated, RunID: "r1", Data: map[string]any{"n": "x"}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(path + ".head"); err != nil {
		t.Fatalf("head anchor missing: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	orig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// 改写最后一条事件（内容与锚点摘要不符）。
	lines := strings.Split(strings.TrimRight(string(orig), "\n"), "\n")
	lines[len(lines)-1] = strings.Replace(lines[len(lines)-1], `"n":"x"`, `"n":"y"`, 1)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, nil, clock.System()); err == nil {
		t.Fatal("tampered tail must be detected via the head anchor")
	}

	// 截掉最后一条事件。
	if err := os.WriteFile(path, []byte(lines[0]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, nil, clock.System()); err == nil {
		t.Fatal("truncated tail must be detected via the head anchor")
	}

	// 没有锚点（旧文件/降级）仍可读。
	if err := os.Remove(path + ".head"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, nil, clock.System()); err != nil {
		t.Fatalf("without anchor the ledger must stay readable: %v", err)
	}
}

// 锚点落后（事件已 fsync、锚点 rename 未完成或掉电丢掉一次更新）是良性窗口：
// 必须可读并把锚点修到当前链尾；否则一次并发/掉电就让账本永久打不开。
func TestHeadAnchorLagIsBenignAndRecovers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := Open(path, nil, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Event{Type: TypeRunCreated, RunID: "r1"}); err != nil {
		t.Fatal(err)
	}
	// 模拟「第一条事件写了锚点，第二条事件写盘后进程崩在 rename 之前」。
	first, err := os.ReadFile(path + ".head")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Event{Type: TypeBuildStarted, RunID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".head", first, 0o600); err != nil {
		t.Fatal(err)
	}
	l2, err := Open(path, nil, clock.System())
	if err != nil {
		t.Fatalf("stale anchor must not brick the ledger: %v", err)
	}
	if err := l2.Close(); err != nil {
		t.Fatal(err)
	}
	// 读取时顺手修复：锚点内容必须被改写到当前链尾（seq=2），而不是仅"能打开"。
	head, err := os.ReadFile(path + ".head")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(head), "2 ") {
		t.Fatalf("anchor was not healed to the file tail: %q", head)
	}
	if _, err := Open(path, nil, clock.System()); err != nil {
		t.Fatalf("healed ledger must reopen: %v", err)
	}
}

// 「锚点领先」分支：读到文件与读到锚点之间写者又落了一条事件时，重读后必须接受
// （而不是把正常并发窗口当作篡改）。
func TestHeadAnchorAheadWithConcurrentAppendAccepted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := Open(path, nil, clock.System())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Event{Type: TypeRunCreated, RunID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	seamBeforeHeadCheck = func(p string) {
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return
		}
		lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
		prevSum := sha256.Sum256([]byte(lines[len(lines)-1]))
		line := []byte(fmt.Sprintf(`{"seq":2,"prev":"%s","type":"run_created","runId":"r1"}`,
			hex.EncodeToString(prevSum[:])))
		f, ferr := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
		if ferr != nil {
			return
		}
		_, _ = f.Write(append(line, '\n'))
		_ = f.Close()
		sum := sha256.Sum256(line)
		_ = os.WriteFile(p+".head", []byte("2 "+hex.EncodeToString(sum[:])+"\n"), 0o600)
	}
	t.Cleanup(func() { seamBeforeHeadCheck = nil })
	l2, err := Open(path, nil, clock.System())
	if err != nil {
		t.Fatalf("concurrent append window must be accepted: %v", err)
	}
	defer l2.Close()
	// 自愈必须同步 lastSeq：否则这里 Append 会复用并发写者的 seq=2。
	if err := l2.Append(Event{Type: TypeBuildStarted, RunID: "r1"}); err != nil {
		t.Fatal(err)
	}
	evs, err := l2.Events()
	if err != nil || len(evs) != 3 || evs[len(evs)-1].Seq != 3 {
		t.Fatalf("append after healing must continue at seq 3: %v %d", err, len(evs))
	}
}
