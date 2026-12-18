// 结果缓存（spec D8）：最多一条封存完成 verdict/身份；比较用单调 Seq，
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
	// tainted：持久化失败过的 key。本进程内绝不再命中（防旧绿盖住新红）；
	// 直到同 key 成功写入一条新记录才解除。
	tainted map[string]bool
}

func OpenCache(path string) (*Cache, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	c := &Cache{path: path}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var e CacheEntry
		if err := json.Unmarshal(sc.Bytes(), &e); err == nil && e.FullKey != "" {
			c.entries = append(c.entries, e)
		}
	}
	f.Close()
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
		e.Seq = max + 1
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	// 内存先落条目：即使持久化失败，本进程内新状态（尤其新红）也必须压过旧绿。
	fail := func(werr error) error {
		c.entries = append(c.entries, e)
		if c.tainted == nil {
			c.tainted = map[string]bool{}
		}
		c.tainted[e.FullKey] = true
		return werr
	}
	f, err := os.OpenFile(c.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fail(err)
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	c.entries = append(c.entries, e)
	if c.tainted != nil {
		delete(c.tainted, e.FullKey)
	}
	return nil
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
	if c.tainted[fullKey] {
		return CacheHit{}, false
	}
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
