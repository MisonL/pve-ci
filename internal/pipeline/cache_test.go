package pipeline

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// P3：cache.jsonl 压实——超限重写后仍保留每键最新条目与最近窗口。
func TestCacheCompactionKeepsLatest(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/cache.jsonl"
	c, err := OpenCache(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	var buf bytes.Buffer
	for i := 0; i < 5000; i++ {
		e := CacheEntry{FullKey: "fk", RunID: "r", Seq: uint64(i + 1), TerminalAt: now, Status: "passed", Evidence: "this-run"}
		b, _ := json.Marshal(e)
		buf.Write(b)
		buf.WriteByte(0x0a)
	}
	// 31 天前的独立键必须被压实丢弃（30 天截断分支）
	old := CacheEntry{FullKey: "fk-old", RunID: "r-old", Seq: 1, TerminalAt: now.Add(-31 * 24 * time.Hour), Status: "passed", Evidence: "this-run"}
	b, _ := json.Marshal(old)
	buf.Write(b)
	buf.WriteByte(0x0a)
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	c2, err := OpenCache(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	if fi.Size() > 8<<20 || len(c2.entries) > 4096 {
		t.Fatalf("cache not compacted: size=%d entries=%d", fi.Size(), len(c2.entries))
	}
	if !c2.entriesMaxSeqEquals(5000) {
		t.Fatalf("compaction must keep latest seq, got entries=%d", len(c2.entries))
	}
	for _, e := range c2.entries {
		if e.FullKey == "fk-old" {
			t.Fatal("entries older than 30d must be dropped by compaction")
		}
	}
	_ = c
}

func (c *Cache) entriesMaxSeqEquals(want uint64) bool {
	for _, e := range c.entries {
		if e.Seq == want {
			return true
		}
	}
	return false
}
