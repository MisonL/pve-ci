package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func guardedStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	s := openTempAt(t, time.Unix(1765600000, 0))
	ctx := context.Background()
	if err := s.CreateProject(ctx, "p1", "P1"); err != nil {
		t.Fatal(err)
	}
	for _, u := range []struct{ id, name, role string }{
		{"admin1", "admin1", "admin"}, {"admin2", "admin2", "admin"},
		{"maint", "maint", "maintainer"}, {"runner1", "runner1", "runner"},
	} {
		if err := s.CreateUserRow(ctx, u.id, u.name, "hash", u.role); err != nil {
			t.Fatal(err)
		}
	}
	return s, ctx
}

func TestAddMemberCheckedRequiresProjectAndActorRole(t *testing.T) {
	s, ctx := guardedStore(t)
	maint := ProjectActor{ProjectID: "p1", ActorID: "maint"}
	if err := s.AddMember(ctx, "p1", "maint", "maintainer"); err != nil {
		t.Fatal(err)
	}
	// maintainer 不能管成员
	if err := s.AddMemberChecked(ctx, maint, "runner1", "viewer"); !errors.Is(err, ErrForbiddenActor) {
		t.Fatalf("maintainer as member admin: %v", err)
	}
	// 项目不存在
	if err := s.AddMemberChecked(ctx, ProjectActor{ProjectID: "ghost", ActorID: "admin1", OrgAdmin: true}, "runner1", "viewer"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown project: %v", err)
	}
	// actor 已不是成员（并发移除）
	if err := s.AddMember(ctx, "p1", "admin1", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMemberChecked(ctx, ProjectActor{ProjectID: "p1", ActorID: "admin1"}, "runner1", "viewer"); err != nil {
		t.Fatalf("project admin must add members: %v", err)
	}
	if err := s.RemoveMember(ctx, "p1", "admin1"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMemberChecked(ctx, ProjectActor{ProjectID: "p1", ActorID: "admin1"}, "runner1", "viewer"); !errors.Is(err, ErrForbiddenActor) {
		t.Fatalf("revoked actor must be refused: %v", err)
	}
}

func TestAddMemberCheckedRejectsUnknownInactiveUserAndBadRole(t *testing.T) {
	s, ctx := guardedStore(t)
	if err := s.AddMember(ctx, "p1", "admin1", "admin"); err != nil {
		t.Fatal(err)
	}
	a := ProjectActor{ProjectID: "p1", ActorID: "admin1"}
	if err := s.AddMemberChecked(ctx, a, "ghost-user", "viewer"); !errors.Is(err, ErrUnknownUser) {
		t.Fatalf("unknown target user: %v", err)
	}
	if err := s.CreateUserRow(ctx, "off", "off", "hash", "runner"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetUserStatus(ctx, "off", "disabled"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMemberChecked(ctx, a, "off", "viewer"); !errors.Is(err, ErrUnknownUser) {
		t.Fatalf("disabled target user: %v", err)
	}
	if err := s.AddMemberChecked(ctx, a, "runner1", "superuser"); err == nil {
		t.Fatal("unknown role must be rejected")
	}
	// actor 自己停用后不得再改成员
	if err := s.SetUserStatus(ctx, "admin1", "disabled"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMemberChecked(ctx, a, "runner1", "viewer"); !errors.Is(err, ErrForbiddenActor) {
		t.Fatalf("disabled actor: %v", err)
	}
}

// 并发降级两名 admin：只允许一次，最后一次必须撞 ErrLastAdmin（事务内复核，不看请求前的快照）。
func TestLastAdminGuardIsAtomicUnderConcurrency(t *testing.T) {
	s, ctx := guardedStore(t)
	if err := s.CreateUserRow(ctx, "solo1", "solo1", "hash", "runner"); err != nil {
		t.Fatal(err)
	}
	// p1 只有 admin1 + solo1 两名 admin，且都是 active
	for _, u := range []string{"admin1", "solo1"} {
		if err := s.AddMember(ctx, "p1", u, "admin"); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	results := make([]error, 2)
	// 相互降级：两个请求并发发生，事务内复核后只能成功一个
	targets := []string{"admin1", "solo1"}
	actors := []string{"solo1", "admin1"}
	for i := range targets {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = s.AddMemberChecked(ctx, ProjectActor{ProjectID: "p1", ActorID: actors[i]}, targets[i], "viewer")
		}(i)
	}
	wg.Wait()
	remaining := 0
	members, err := s.ListMembers(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		if m.Role == "admin" {
			remaining++
		}
	}
	if remaining == 0 {
		t.Fatalf("both demotions succeeded, project left with no admin: %v", results)
	}
	if remaining != 1 {
		t.Fatalf("remaining admins = %d, want 1 (members %+v)", remaining, members)
	}
}

func TestRemoveMemberChecked(t *testing.T) {
	s, ctx := guardedStore(t)
	if err := s.AddMember(ctx, "p1", "admin1", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveMemberChecked(ctx, ProjectActor{ProjectID: "p1", ActorID: "admin1"}, "admin1"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("last admin removal: %v", err)
	}
	if err := s.RemoveMemberChecked(ctx, ProjectActor{ProjectID: "p1", ActorID: "admin1", OrgAdmin: true}, "admin1"); err != nil {
		t.Fatalf("org admin may force-remove the last admin: %v", err)
	}
	// 恢复后测非成员目标与降权 actor
	if err := s.AddMember(ctx, "p1", "admin1", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMember(ctx, "p1", "admin2", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveMemberChecked(ctx, ProjectActor{ProjectID: "p1", ActorID: "admin1"}, "nobody"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown member: %v", err)
	}
	if err := s.RemoveMember(ctx, "p1", "admin1"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveMemberChecked(ctx, ProjectActor{ProjectID: "p1", ActorID: "admin1"}, "admin2"); !errors.Is(err, ErrForbiddenActor) {
		t.Fatalf("actor without membership: %v", err)
	}
}

// 停用账号不得算作「还有另一名 admin」：否则最后一名在职 admin 会被并发移除。
func TestInactiveAdminDoesNotCountAsOtherAdmin(t *testing.T) {
	s, ctx := guardedStore(t)
	if err := s.AddMember(ctx, "p1", "admin1", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMember(ctx, "p1", "admin2", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetUserStatus(ctx, "admin2", "disabled"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveMemberChecked(ctx, ProjectActor{ProjectID: "p1", ActorID: "admin1"}, "admin1"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("disabled co-admin must not unlock removal: %v", err)
	}
}

func TestPutCIConfigCheckedAndSnapshotChecked(t *testing.T) {
	s, ctx := guardedStore(t)
	if err := s.AddMember(ctx, "p1", "maint", "maintainer"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMember(ctx, "p1", "runner1", "runner"); err != nil {
		t.Fatal(err)
	}
	maint := ProjectActor{ProjectID: "p1", ActorID: "maint"}
	runner := ProjectActor{ProjectID: "p1", ActorID: "runner1"}
	if err := s.PutCIConfigChecked(ctx, maint, "sha-c1", "2", []byte(`{"schemaVersion":2}`)); err != nil {
		t.Fatalf("maintainer publish: %v", err)
	}
	if err := s.PutCIConfigChecked(ctx, runner, "sha-c2", "2", []byte(`{"schemaVersion":2}`)); !errors.Is(err, ErrForbiddenActor) {
		t.Fatalf("runner publish must be refused: %v", err)
	}
	// 项目被并发删除后不得再写入配置/快照
	if err := s.DeleteProject(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutCIConfigChecked(ctx, maint, "sha-c3", "2", []byte(`{}`)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("config after project delete: %v", err)
	}
	if err := s.PutSnapshotChecked(ctx, SnapshotRow{Project: "p1", TarSHA: "t", ContentSHA: "c", Actor: "maint"}, maint); !errors.Is(err, ErrNotFound) {
		t.Fatalf("snapshot after project delete: %v", err)
	}
}

func TestCreateRunRequiresProjectActor(t *testing.T) {
	s, ctx := guardedStore(t)
	if err := s.AddMember(ctx, "p1", "runner1", "runner"); err != nil {
		t.Fatal(err)
	}
	base := func(actor string, auth *ProjectActor) CreateRunParams {
		return CreateRunParams{ID: "r-" + actor, Project: "p1", Actor: actor, Cluster: "c1",
			TarSHA: "t", ConfigSHA: "c", FlagsJSON: "{}", IdempotencyKey: "k-" + actor,
			RequestHash: "rh", Auth: auth}
	}
	if _, _, err := s.CreateRun(ctx, base("runner1", &ProjectActor{ProjectID: "p1", ActorID: "runner1"})); err != nil {
		t.Fatalf("runner submit: %v", err)
	}
	// viewer 不能提交
	if err := s.AddMember(ctx, "p1", "viewer1", "viewer"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateUserRow(ctx, "viewer1", "viewer1", "hash", "viewer"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateRun(ctx, base("viewer1", &ProjectActor{ProjectID: "p1", ActorID: "viewer1"})); !errors.Is(err, ErrForbiddenActor) {
		t.Fatalf("viewer submit must be refused: %v", err)
	}
	// 非成员（含被移除的）不能提交
	if _, _, err := s.CreateRun(ctx, base("ghost", &ProjectActor{ProjectID: "p1", ActorID: "ghost"})); !errors.Is(err, ErrForbiddenActor) {
		t.Fatalf("non-member submit must be refused: %v", err)
	}
	// 项目不存在
	if _, _, err := s.CreateRun(ctx, CreateRunParams{ID: "r-x", Project: "ghost", Actor: "runner1",
		IdempotencyKey: "k-x", RequestHash: "rh", Auth: &ProjectActor{ProjectID: "ghost", ActorID: "runner1"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown project: %v", err)
	}
	// 不传 Auth 时保持原语义（内部/迁移路径）
	if _, _, err := s.CreateRun(ctx, CreateRunParams{ID: "r-internal", Project: "p1", Actor: "system",
		IdempotencyKey: "k-i", RequestHash: "rh"}); err != nil {
		t.Fatalf("unauthenticated internal create: %v", err)
	}
}
