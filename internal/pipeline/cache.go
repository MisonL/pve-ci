// 结果缓存（v3 §13.2 构建缓存与结果缓存）：最多一条封存完成 verdict/身份；比较用单调 Seq，
// 晚到的旧绿不得覆盖新红；仅 passed+this-run+产物在内容寻址存储中才可短路 no_change。
package pipeline

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type CacheEntry struct {
	FullKey     string    `json:"fullKey"`
	PreKey      string    `json:"preKey,omitempty"`
	RunID       string    `json:"runId"`
	Seq         uint64    `json:"seq"`
	TerminalAt  time.Time `json:"terminalAt"`
	Status      string    `json:"status"`
	Evidence    string    `json:"evidence"`
	ProductsSHA string    `json:"productsSha,omitempty"`
}

type CacheHit struct {
	RunID       string
	AgeHours    int
	ProductsSHA string
}

type Cache struct {
	mu      sync.Mutex
	path    string
	entries []CacheEntry
	// tainted：key -> 最近一次「新记录没能落盘」的 seq。只要盘上没有 seq 更大的成功
	// 记录，这个键就不得命中；tombstone 会写进文件，所以重启后判定不变（否则旧绿会把
	// 这次没写进去的失败洗成 no_change）。同 key 成功写入更新记录时解除。
	tainted map[string]uint64
}

// Tombstone 是「本应写入但没写进去」的占位行：只用于让 tainted 跨重启生效，
// 不参与 Lookup 的命中判定，也不会被 Entries() 当成缓存条目返回给 GC/巡检。
type tombstone struct {
	FullKey string `json:"fullKey"`
	Seq     uint64 `json:"seq"`
	RunID   string `json:"runId,omitempty"`
	IsTomb  bool   `json:"tombstone"`
}

func OpenCache(path string) (*Cache, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	c := &Cache{path: path, tainted: map[string]uint64{}}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		// 主文件还没生成时，sidecar 里可能有上一进程的 taint（比如路径被换过）。
		c.readTombstonesLocked(c.taintPath())
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var e CacheEntry
		if err := json.Unmarshal(sc.Bytes(), &e); err == nil && e.FullKey != "" {
			c.entries = append(c.entries, e)
			continue
		}
		// 同一文件里的 tombstone 行（写失败时追加的），与 sidecar 同语义。
		var t tombstone
		if err := json.Unmarshal(sc.Bytes(), &t); err == nil && t.IsTomb && t.FullKey != "" {
			c.markTaintedLocked(t.FullKey, t.Seq)
		}
	}
	f.Close()
	c.readTombstonesLocked(c.taintPath())
	if len(c.tainted) == 0 {
		// 没有活跃 taint 就不必一直带着 map（GC/巡检按 nil 处理）。
		c.tainted = nil
	}
	// 压实：文件/条目超限时按 fullKey 保留 Seq 最大 + 30 天窗口，原子重写（防慢性无界增长）。
	if fi, serr := os.Stat(path); serr == nil && (fi.Size() > 8<<20 || len(c.entries) > 4096) {
		_ = c.compactLocked(time.Now().UTC())
	}
	return c, nil
}

// compactLocked：保留每 fullKey 的 Seq 最大条目；丢弃 30 天前的非最新条目。调用方需自持锁或独占期。
func (c *Cache) compactLocked(now time.Time) error {
	keep := map[string]CacheEntry{}
	for _, e := range c.entries {
		cur, ok := keep[e.FullKey]
		if !ok || e.Seq > cur.Seq {
			keep[e.FullKey] = e
		}
	}
	var out []CacheEntry
	cutoff := now.Add(-30 * 24 * time.Hour)
	for _, e := range keep {
		if e.TerminalAt.Before(cutoff) {
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	var buf bytes.Buffer
	for _, e := range out {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		buf.Write(b)
		buf.WriteByte(0x0a)
	}
	tmp := c.path + ".compact.tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, c.path); err != nil {
		return err
	}
	c.entries = out
	return nil
}

func (c *Cache) Record(e CacheEntry) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.Seq == 0 { // 单调序号由库分配，不依赖墙钟（时钟跳变/冻结也保持裁决正确）
		var max uint64
		for _, x := range c.entries {
			if x.Seq > max {
				max = x.Seq
			}
		}
		// tombstone 的 seq 也参与取号：否则重启后新记录会与 taint 同号，
		// 清不掉 taint（Lookup 判定用「盘上没有 seq 更大的成功记录」）。
		for _, taintedSeq := range c.tainted {
			if taintedSeq > max {
				max = taintedSeq
			}
		}
		e.Seq = max + 1
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	// 内存先落条目：即使持久化失败，本进程内新状态（尤其新红）也必须压过旧绿。
	fail := func(werr error) error {
		c.entries = append(c.entries, e)
		c.markTaintedLocked(e.FullKey, e.Seq)
		c.persistTaintLocked(e)
		return werr
	}
	f, err := os.OpenFile(c.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		defer f.Close()
		if _, werr := f.Write(append(b, '\n')); werr != nil {
			err = werr
		} else if serr := f.Sync(); serr != nil {
			err = serr
		}
	}
	if err != nil {
		return fail(err)
	}
	c.entries = append(c.entries, e)
	if _, ok := c.tainted[e.FullKey]; ok && e.Seq > c.tainted[e.FullKey] {
		delete(c.tainted, e.FullKey)
		if len(c.tainted) == 0 {
			c.tainted = nil
		}
		// taint 解除后把 sidecar 重写一遍，别让它只增不减。
		c.rewriteTombstonesLocked()
	}
	return nil
}

// taintPath 是 tombstone 的备用落盘位置：主文件写不进去（只读、被换成目录、损坏）时，
// 同目录的 sidecar 仍能记下「这个键的最新状态没有落盘」这件事。
func (c *Cache) taintPath() string { return c.path + ".taint" }

func (c *Cache) markTaintedLocked(key string, seq uint64) {
	if c.tainted == nil {
		c.tainted = map[string]uint64{}
	}
	if seq > c.tainted[key] {
		c.tainted[key] = seq
	}
}

// persistTaintLocked 在记录写失败后落一条 tombstone：先试主文件，失败再试 sidecar。
// 两处都写不进（整个目录不可写）时只剩内存态——这条残余风险写在注释里：那种盘上
// 连旧绿都无法更新，运维必须从写失败的返回值里看到（Record 仍返回 err）。
func (c *Cache) persistTaintLocked(e CacheEntry) {
	line, err := json.Marshal(tombstone{FullKey: e.FullKey, Seq: e.Seq, RunID: e.RunID, IsTomb: true})
	if err != nil {
		return
	}
	if appendLine(c.path, line) == nil {
		return
	}
	_ = appendLine(c.taintPath(), line)
}

func appendLine(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

// readTombstonesLocked 读 sidecar 里的 tombstone 行；缺失或读不动就当作没有
// （没有 tombstone 只可能让判定偏乐观一次，且 Record 的失败仍会返回给调用方）。
func (c *Cache) readTombstonesLocked(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16<<10), 1<<20)
	for sc.Scan() {
		var t tombstone
		if err := json.Unmarshal(sc.Bytes(), &t); err == nil && t.IsTomb && t.FullKey != "" {
			c.markTaintedLocked(t.FullKey, t.Seq)
		}
	}
}

// rewriteTombstonesLocked 只保留仍然活跃的 taint，防止 sidecar 无界增长。
func (c *Cache) rewriteTombstonesLocked() {
	var buf bytes.Buffer
	for k, seq := range c.tainted {
		line, err := json.Marshal(tombstone{FullKey: k, Seq: seq, IsTomb: true})
		if err != nil {
			return
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	tmp := c.taintPath() + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, c.taintPath())
}

// Entries 返回全部缓存条目（只读快照，供 GC/巡检）。
func (c *Cache) Entries() []CacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]CacheEntry, len(c.entries))
	copy(out, c.entries)
	return out
}

// Lookup 取同一 fullKey 下 Seq 最大的一条；必须是 passed+this-run、未过期、产物可寻址。
func (c *Cache) Lookup(fullKey string, maxAge time.Duration, now time.Time, productsExist bool) (CacheHit, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var best *CacheEntry
	for i := range c.entries {
		e := &c.entries[i]
		if e.FullKey != fullKey {
			continue
		}
		if best == nil || e.Seq > best.Seq {
			best = e
		}
	}
	// taint 比盘上最新的记录还新（或同样新）：说明有一次更新没写进来，
	// 此时命中旧绿等于把失败洗成 no_change。
	if seq, ok := c.tainted[fullKey]; ok && (best == nil || best.Seq <= seq) {
		return CacheHit{}, false
	}
	if best == nil || best.Status != "passed" || best.Evidence != "this-run" {
		return CacheHit{}, false
	}
	age := now.Sub(best.TerminalAt)
	if age < 0 {
		age = 0
	}
	if age > maxAge || !productsExist {
		return CacheHit{}, false
	}
	return CacheHit{RunID: best.RunID, AgeHours: int(age.Hours()), ProductsSHA: best.ProductsSHA}, true
}
