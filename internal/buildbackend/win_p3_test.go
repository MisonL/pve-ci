package buildbackend

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/prodpath"
)

// WIN-P3-13：build[].id 此前原样写进 build.sh 的 `# step <id>` 注释。含换行的 id 就是
// 往构建脚本里注入一行命令 —— ci.json 由项目自己写，等于项目能在受信的构建环境里执行
// 任意脚本，绕开 steps 的超时/日志/断言体系。
func TestBuildScriptSanitizesStepID(t *testing.T) {
	var doc ciDoc
	raw := `{"build":[{"id":"compile\nrm -rf /\n","cmd":"go build ./..."}]}`
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	script, err := buildScript(&doc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(script, "\nrm -rf /") {
		t.Fatalf("step id injected a script line:\n%s", script)
	}
	var comment string
	for _, line := range strings.Split(script, "\n") {
		if strings.HasPrefix(line, "# step ") {
			comment = line
			break
		}
	}
	if comment == "" {
		t.Fatalf("no step comment in script:\n%s", script)
	}
	if strings.ContainsAny(strings.TrimPrefix(comment, "# step "), "\n\r") {
		t.Fatalf("comment line must be single-line: %q", comment)
	}
	if !strings.Contains(script, "go build ./...") {
		t.Fatalf("the step command itself must survive sanitising:\n%s", script)
	}
}

// WIN-P2-5：配置层、ISO 组装层与这里的产物名谓词必须是同一份。曾经各写一遍时，
// ci.json 放行 `bin\app.exe` 这类写法，到远端才失败并归成 infra_failed。
func TestValidProductNameSharesProdpathPredicate(t *testing.T) {
	for _, name := range []string{
		"bin/app.exe", "..foo.exe", "bin/my app.exe", "bin/$(x).exe", "bin/a`b.exe",
		"bin\\app.exe", "bin/%TEMP%.exe", "bin/app.exe ", "bin/app.exe.",
		"C:/Windows/app.exe", "bin/a|b.exe", "bin/a>b.exe", "bin/a\x01b.exe",
		"", "/", "bin//app.exe", "bin/../app.exe", "./bin",
	} {
		if got, want := validProductName(name), prodpath.ValidRepoRel(name); got != want {
			t.Errorf("validProductName(%q)=%v but prodpath says %v", name, got, want)
		}
	}
	// % 单独钉住：产物名会被拼进 `cmd /c tar.exe -cf - ... -- "name"`，cmd 在把 argv 交给
	// tar 之前先展开 %VAR%，等于让一个文件名去读构建机的环境变量。
	if validProductName("bin/%PATH%.exe") {
		t.Fatal("% must be rejected in a product name")
	}
}

// WIN-P3-12：mainScript 检查产物用 Test-Path，目录也「存在」。stage.from 指到目录时
// 后续 Get-FileHash 抛错，一次配置写错被读成构建机故障（可重试的 infra 失败）。
func TestMainScriptProductCheckRequiresLeaf(t *testing.T) {
	b := newWindowsCI(okConfig(), (&fakeExec{}).fn).(*windowsCI)
	nonce := "0123456789abcdef0123456789abcdef"
	script := decodePSCommand(t, b.mainScript(`C:\ci\runs\x`, "#!/bin/bash\n", []string{"bin/app.exe"}, nonce))
	lines := 0
	for _, line := range strings.Split(script, "\n") {
		if !strings.Contains(line, "bin/app.exe") || !strings.Contains(line, "Test-Path") {
			continue
		}
		lines++
		if !strings.Contains(line, "-PathType Leaf") {
			t.Fatalf("product existence check must require a file, not a directory:\n%s", line)
		}
	}
	if lines == 0 {
		t.Fatalf("no product Test-Path check found in script:\n%s", script)
	}
}
