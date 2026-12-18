package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/testutil"
)

// gatedReader 先交付全部字节，再阻塞在 gate 上：用于在“读入完成、尚未登记”的窗口里
// 注入故障（关闭 DB），稳定复现登记失败路径。
type gatedReader struct {
	data []byte
	off  int
	hit  chan struct{}
	gate chan struct{}
	once sync.Once
}

func (g *gatedReader) Read(p []byte) (int, error) {
	if g.off < len(g.data) {
		n := copy(p, g.data[g.off:])
		g.off += n
		return n, nil
	}
	g.once.Do(func() { close(g.hit) })
	<-g.gate
	return 0, io.EOF
}

func runFailingSaveAuthorized(t *testing.T, s *Store, st *store.Store, a store.ProjectActor, data []byte) error {
	t.Helper()
	g := &gatedReader{data: data, hit: make(chan struct{}), gate: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := s.SaveAuthorized(context.Background(), a, g, 1<<20)
		done <- err
	}()
	<-g.hit // 字节已全部读入，Save 正阻塞在下一次 Read
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	close(g.gate)
	return <-done
}

// 登记失败（上传者落盘期间被降权 / DB 出错）时，本次调用刚落盘的快照文件必须回收，
// 不能留下无 DB 行的孤儿文件。
func TestSaveAuthorizedRemovesFileWhenRegistrationFails(t *testing.T) {
	s, st := openAuthorizedSource(t)
	b, err := os.ReadFile(testutil.MkTarBody(t, "main.go", "package main\n"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	tarSHA := hex.EncodeToString(sum[:])
	a := store.ProjectActor{ProjectID: "p1", ActorID: "u1"}
	if err := runFailingSaveAuthorized(t, s, st, a, b); err == nil {
		t.Fatal("registration with closed DB must fail")
	}
	if _, err := os.Stat(s.snapshotPath(tarSHA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan snapshot file left behind: stat err = %v", err)
	}
}

// 文件按 tarSHA 跨项目共享：若别的项目已登记同一 tarSHA，本次登记失败不得删掉
// 别人引用的文件（否则留下有行无文件的悬空引用）。
func TestSaveAuthorizedKeepsFileReferencedByOtherProject(t *testing.T) {
	s, st := openAuthorizedSource(t)
	ctx := context.Background()
	if err := st.CreateProject(ctx, "p2", "P2"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(testutil.MkTarBody(t, "main.go", "package main\n"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	tarSHA := hex.EncodeToString(sum[:])
	if err := os.MkdirAll(filepath.Join(s.root, "sources"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.snapshotPath(tarSHA), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSnapshot(ctx, store.SnapshotRow{Project: "p2", TarSHA: tarSHA, ContentSHA: "x", Actor: "u9", Size: int64(len(b))}); err != nil {
		t.Fatal(err)
	}
	a := store.ProjectActor{ProjectID: "p1", ActorID: "u1"}
	if err := runFailingSaveAuthorized(t, s, st, a, b); err == nil {
		t.Fatal("registration with closed DB must fail")
	}
	if _, err := os.Stat(s.snapshotPath(tarSHA)); err != nil {
		t.Fatalf("shared snapshot file must survive failed registration: %v", err)
	}
}
