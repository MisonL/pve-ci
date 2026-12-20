package worker

import (
	"context"
	"errors"
	"testing"
)

// flags_json 是 ActiveRunByKey 的合并键（精确匹配）。语义等价的 flags 因缺省值、
// 字段序或空白不同而序列化不一时，本应合并的重复提交此前不会合并。
func TestCoalesceMatchesEquivalentFlagsJSON(t *testing.T) {
	fx := newWorkerFx(t)
	leader := fx.submit("tar1", `{}`, "k1")
	for i, raw := range []string{
		`{"coalesce":true}`,
		`{"force":false, "keepOnFailure":false}`,
		`{ "noDestroy" : false }`,
		`{"force":false,"noDestroy":false,"keepOnFailure":false,"coalesce":true}`,
	} {
		got := fx.submit("tar1", raw, "k-equiv-"+string(rune('a'+i)))
		if got.AttachedTo != leader.ID {
			t.Fatalf("flags %s must coalesce onto %s, got attachedTo=%q", raw, leader.ID, got.AttachedTo)
		}
	}
	// 语义不同的 flags 仍须分开（空白不影响差异判定）。
	other := fx.submit("tar1", `{ "force" : true }`, "k-force")
	if other.AttachedTo != "" {
		t.Fatalf("force=true must not coalesce with default flags, attachedTo=%q", other.AttachedTo)
	}
}

// flags 是外部输入：未知键（拼错的旗标）和坏 JSON 必须拒绝，而不是静默当成默认值。
func TestSubmitRejectsInvalidFlags(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	submit := func(flags string) error {
		_, _, err := fx.w.Submit(ctx, SubmitParams{
			Project: "p1", Actor: "u1", TarSHA: "tar1", ConfigSHA: "cfg1",
			FlagsJSON: flags, IdempotencyKey: "k-" + flags, RequestHash: "rh-" + flags,
		})
		return err
	}
	for _, raw := range []string{`{"norestart":true}`, `{"force":`, `[]`, `"force"`, `{"coalesce":"yes"}`} {
		if err := submit(raw); !errors.Is(err, ErrBadFlags) {
			t.Fatalf("flags %s: err=%v, want ErrBadFlags", raw, err)
		}
	}
	// 合法 flags 仍可提交；被拒的提交不得留下 run。
	if err := submit(`{"keepOnFailure":true}`); err != nil {
		t.Fatalf("valid flags rejected: %v", err)
	}
	runs, err := fx.st.ListRuns(ctx, "p1", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("runs = %d, want 1 (rejected submits must not create runs)", len(runs))
	}
}

// ci.json 的 vm.template 与控制面配置不一致时提交期即拒：这类配置注定在 clone 期
// 失败（传输层按配置模板校验，返回 ErrTokenInvalid），没必要先占一次 vmid。
func TestSubmitRejectsConfigTemplateMismatch(t *testing.T) {
	fx := newWorkerFx(t)
	ctx := context.Background()
	submit := func(cfgSHA string) error {
		_, _, err := fx.w.Submit(ctx, SubmitParams{
			Project: "p1", Actor: "u1", TarSHA: "tar1", ConfigSHA: cfgSHA,
			FlagsJSON: "{}", IdempotencyKey: "k-" + cfgSHA, RequestHash: "rh-" + cfgSHA,
		})
		return err
	}
	if err := fx.st.PutCIConfig(ctx, "p1", "cfg-mismatch", "2", []byte(`{"schemaVersion":2,"vm":{"template":950}}`)); err != nil {
		t.Fatal(err)
	}
	if err := submit("cfg-mismatch"); !errors.Is(err, ErrTemplateMismatch) {
		t.Fatalf("mismatched template: err=%v, want ErrTemplateMismatch", err)
	}
	if err := fx.st.PutCIConfig(ctx, "p1", "cfg-match", "2", []byte(`{"schemaVersion":2,"vm":{"template":899}}`)); err != nil {
		t.Fatal(err)
	}
	if err := submit("cfg-match"); err != nil {
		t.Fatalf("matching template must be accepted: %v", err)
	}
}
