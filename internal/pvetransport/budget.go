// 单 run 证据读取预算：FileReadAll 单文件上限在 SSHTransport 内执行，
// 这里管住同一 run 内所有 FileReadAll 的累计量（spec §2：64MiB/文件、512MiB/run）。
package pvetransport

import (
	"context"
	"fmt"
	"sync"
)

// RunReadBudget 是单 run 内全部取证读取的累计上限。
const RunReadBudget = 512 << 20

type budgetTransport struct {
	Transport
	mu   sync.Mutex
	left int64
}

// NewReadBudget 给 Transport 叠加单 run 读取预算；total <= 0 时不做限制。
func NewReadBudget(inner Transport, total int64) Transport {
	if inner == nil || total <= 0 {
		return inner
	}
	return &budgetTransport{Transport: inner, left: total}
}

func (b *budgetTransport) FileReadAll(ctx context.Context, vmid int, path string) ([]byte, error) {
	data, err := b.Transport.FileReadAll(ctx, vmid, path)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if int64(len(data)) > b.left {
		return nil, fmt.Errorf("FileReadAll: run evidence budget exhausted (512MiB) reading %s", path)
	}
	b.left -= int64(len(data))
	return data, nil
}
