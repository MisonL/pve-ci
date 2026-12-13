// 结果缓存（spec D8）：最多一条封存完成 verdict/身份；比较用单调 Seq，
// 晚到的旧绿不得覆盖新红；仅 passed+this-run+产物在内容寻址存储中才可短路 no_change。
package pipeline

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type CacheEntry struct {
	FullKey    string    `json:"fullKey"`
	PreKey     string    `json:"preKey,omitempty"`
	RunID      string    `json:"runId"`
	Seq        uint64    `json:"seq"`
	TerminalAt time.Time `json:"terminalAt"`
	Status     string    `json:"status"`
	Evidence   string    `json:"evidence"`
	ProductsSHA string   `json:"productsSha,omitempty"`
}

type CacheHit struct {
	RunID      string
	AgeHours   int
	ProductsSHA string
}

type Cache struct {
	mu      sync.Mutex
	path    string
	entries []CacheEntry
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
	return c, nil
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
	f, err := os.OpenFile(c.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	c.entries = append(c.entries, e)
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
