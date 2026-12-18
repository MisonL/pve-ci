package source

import (
	"context"
	"io"
	"os"
	"testing"

	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/testutil"
)

func openAuthorizedSource(t *testing.T) (*Store, *store.Store) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(t.TempDir()+"/state.db", store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.CreateProject(ctx, "p1", "P1"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateUserRow(ctx, "u1", "u1", "h", "runner"); err != nil {
		t.Fatal(err)
	}
	if err := st.AddMember(ctx, "p1", "u1", "runner"); err != nil {
		t.Fatal(err)
	}
	return NewStore(t.TempDir(), st), st
}

// SaveAuthorized 必须先在同一事务语义下复核上传者仍是项目 runner+：
// 被移除成员、降为 viewer、或项目不存在都必须拒绝，且不落任何文件或行。
func TestSaveAuthorizedRequiresActiveRunner(t *testing.T) {
	ctx := context.Background()
	s, st := openAuthorizedSource(t)
	tarPath := testutil.MkTarBody(t, "main.go", "package main\n")
	open := func() io.Reader {
		f, err := os.Open(tarPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	a := store.ProjectActor{ProjectID: "p1", ActorID: "u1"}
	row, err := s.SaveAuthorized(ctx, a, open(), 1<<20)
	if err != nil {
		t.Fatalf("runner upload: %v", err)
	}
	if row.Project != "p1" || row.Actor != "u1" {
		t.Fatalf("row = %+v", row)
	}

	// 被降为 viewer：拒绝
	if err := st.AddMember(ctx, "p1", "u1", "viewer"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveAuthorized(ctx, a, open(), 1<<20); err == nil {
		t.Fatal("viewer upload must be refused")
	}
	// 项目不存在：ErrNotFound
	if err := st.AddMember(ctx, "p1", "u1", "runner"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveAuthorized(ctx, store.ProjectActor{ProjectID: "ghost", ActorID: "u1"}, open(), 1<<20); err == nil {
		t.Fatal("upload to unknown project must be refused")
	}
	// 被移除：ErrForbiddenActor
	if err := st.RemoveMember(ctx, "p1", "u1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveAuthorized(ctx, a, open(), 1<<20); err == nil {
		t.Fatal("removed member upload must be refused")
	}
}
