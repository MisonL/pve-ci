package buildbackend

import (
	"strings"
	"testing"
)

// 产品名允许 $、反引号与空格（validProductName 的口径与 ciproj 的 stage.from 同宽），
// 但写进 PowerShell 脚本时必须放在单引号字面量里：双引号里 $(...) 与反引号会被
// 构建机展开执行。此前 MANIFEST 行用双引号字符串内插 q(f)（psQuote 只转义 '），
// stage.from = "bin/$(x).exe" 会在远端被当成子表达式。
func TestMainScriptQuotesProductNameAsLiteral(t *testing.T) {
	b := newWindowsCI(okConfig(), (&fakeExec{}).fn).(*windowsCI)
	name := "bin/$(calc).exe`id"
	script := decodePSCommand(t, b.mainScript(`C:\ci\runs\x`, "#!/bin/bash\n", []string{name}, "0123456789abcdef0123456789abcdef"))
	for _, line := range strings.Split(script, "\n") {
		if !strings.Contains(line, "MANIFEST") {
			continue
		}
		if strings.Contains(line, "\""+name) || strings.Contains(line, "  "+name+"\"") {
			t.Fatalf("MANIFEST line interpolates product name in a double-quoted PS string:\n%s", line)
		}
		if !strings.Contains(line, "'  "+name+"'") {
			t.Fatalf("MANIFEST line must embed product name as a single-quoted literal:\n%s", line)
		}
		return
	}
	t.Fatalf("no MANIFEST line in script:\n%s", script)
}
