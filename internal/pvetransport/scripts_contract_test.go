package pvetransport

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 穷举契约（AST + go/types 自动枚举，非手工清单）：**包级**扫描全部非测试 .go 文件中
// 类型为 ScriptID 的常量，必须各有 scriptDefs 条目，且不得含未声明常量——防"加常量忘加脚本"复发。
func TestAllScriptIDsDefined(t *testing.T) {
	fset := token.NewFileSet()
	var files []*ast.File
	pkgFiles, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range pkgFiles {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, perr := parser.ParseFile(fset, name, nil, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatal("no package files found")
	}
	// 空桩 importer：ScriptID 常量不依赖外部包类型；本地模块 import 无法被 importer.Default
	// 解析（模块模式），桩返回空包并吞掉由此产生的类型错误，仅用于枚举常量值。
	std := importer.Default()
	imp := importerFunc(func(path string) (*types.Package, error) {
		if strings.HasPrefix(path, "github.com/MisonL/pve-ci/") { // 模块内包 → 空桩
			p := types.NewPackage(path, path[strings.LastIndex(path, "/")+1:])
			p.MarkComplete()
			return p, nil
		}
		return std.Import(path) // 标准库走真 importer
	})
	conf := types.Config{Importer: imp, Error: func(error) {}}
	// 桩包导致的外部符号“未定义”类型错误可忽略：常量值已在作用域内，枚举不依赖它们。
	pkg, _ := conf.Check("github.com/MisonL/pve-ci/internal/pvetransport", fset, files, nil)
	if pkg == nil {
		t.Fatal("typecheck produced no package scope")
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

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }
