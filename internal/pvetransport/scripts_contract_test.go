package pvetransport

import "testing"

// 穷举契约：每个 ScriptID 常量都必须有 scriptDefs 条目——本轮 P2 的教训
// （只加常量不加脚本 → HostSh 在触网前 ErrTokenInvalid，调用方吞错即成死路）。
func TestAllScriptIDsDefined(t *testing.T) {
	all := []struct {
		name string
		id   ScriptID
	}{
		{"SProbeThinWater", SProbeThinWater},
		{"SProbeVgs", SProbeVgs},
		{"SSha256", SSha256},
		{"SISOPathResolve", SISOPathResolve},
		{"SISOVerifyDelete", SISOVerifyDelete},
		{"SLogMirrorPut", SLogMirrorPut},
		{"SLogMirrorGet", SLogMirrorGet},
		{"SLogMirrorProbeDelete", SLogMirrorProbeDelete},
		{"SSHSessionAudit", SSHSessionAudit},
		{"STaskStatus", STaskStatus},
		{"STaskLog", STaskLog},
	}
	for _, e := range all {
		if _, ok := scriptDefs[e.id]; !ok {
			t.Errorf("ScriptID %s has no scriptDefs entry (HostSh would fail before touching network)", e.name)
		}
	}
	// 反向：scriptDefs 不得有未在常量清单中的残留
	known := map[ScriptID]bool{}
	for _, e := range all {
		known[e.id] = true
	}
	for id := range scriptDefs {
		if !known[id] {
			t.Errorf("scriptDefs has entry for unknown ScriptID %d", id)
		}
	}
}

// 探针删除脚本的受控白名单：只匹配 ci-log-probe-*.jsonl。
func TestMirrorProbeDeleteGuarded(t *testing.T) {
	def := scriptDefs[SLogMirrorProbeDelete]
	if def.body == "" {
		t.Fatal("no body")
	}
	if !contains(def.body, "/mnt/pve-data/ci-log-probe-*.jsonl") || !contains(def.body, "exit 66") {
		t.Fatalf("probe delete must be path-guarded: %s", def.body)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
