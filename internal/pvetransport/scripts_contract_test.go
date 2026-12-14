package pvetransport

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"strconv"
	"strings"
	"testing"
)

// 穷举契约（AST + go/types 自动枚举，非手工清单）：transport.go 中类型为 ScriptID 的
// 全部常量必须各有 scriptDefs 条目，且 scriptDefs 不得含未声明常量——防"加常量忘加脚本"复发。
func TestAllScriptIDsDefined(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "transport.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	conf := types.Config{Importer: importer.Default()}
	pkg, err := conf.Check("example.local/pve-ci/internal/pvetransport", fset, []*ast.File{f}, nil)
	if err != nil {
		t.Fatalf("typecheck transport.go: %v", err)
	}
	declared := map[ScriptID]string{}
	for _, name := range pkg.Scope().Names() {
		c, ok := pkg.Scope().Lookup(name).(*types.Const)
		if !ok {
			continue
		}
		named, ok := c.Type().(*types.Named)
		if !ok || named.Obj().Name() != "ScriptID" {
			continue
		}
		v, err := strconv.ParseInt(c.Val().ExactString(), 0, 64)
		if err != nil {
			t.Fatalf("const %s value unparsable: %v", name, err)
		}
		declared[ScriptID(v)] = name
	}
	if len(declared) == 0 {
		t.Fatal("AST enumeration found no ScriptID constants (test broken)")
	}
	for id, name := range declared {
		if _, ok := scriptDefs[id]; !ok {
			t.Errorf("ScriptID %s(%d) has no scriptDefs entry (HostSh would fail before touching network)", name, id)
		}
	}
	for id := range scriptDefs {
		if _, ok := declared[id]; !ok {
			t.Errorf("scriptDefs has entry for undeclared ScriptID %d", id)
		}
	}
}

// 探针删除脚本的受控白名单：只匹配 ci-log-probe-*.jsonl。
func TestMirrorProbeDeleteGuarded(t *testing.T) {
	def := scriptDefs[SLogMirrorProbeDelete]
	if def.body == "" {
		t.Fatal("no body for SLogMirrorProbeDelete")
	}
	if !strings.Contains(def.body, "/mnt/pve-data/ci-log-probe-*.jsonl") || !strings.Contains(def.body, "exit 66") {
		t.Fatalf("probe delete must be path-guarded: %s", def.body)
	}
}
