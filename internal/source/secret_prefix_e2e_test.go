package source

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 端到端钉住「已知前缀的凭据靠谁拦住」：上传扫描对 `ghp_`/`glpat-`/`npm_` 这类前缀有
// **无条件命中的直规则**（secretscan.go），所以即使赋值型规则的 verify（credential.
// LooksLikeCredential）因为占位符词放行，直规则仍然拒收。credential 包那次收口属于
// 纵深防御，不是补一个端到端漏判——这条测试就是把这个事实写在真防线上。

func scanFile(t *testing.T, content string) bool {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "payload.txt")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	hit, err := scanSecrets(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return hit
}

func TestDirectPrefixRuleCoversPlaceholderMarkedToken(t *testing.T) {
	// 前缀 + 混排体，且整串带 "sample" 占位符词：verify 会想放行，直规则必须拦住。
	marked := "access_token = \"" + "ghp_" + "SampleValue1234567890AbCdEf" + "\"\n"
	if !scanFile(t, marked) {
		t.Fatalf("direct prefix rule must reject %q", strings.TrimSpace(marked))
	}
	// 同形态走 glpat/npm 前缀也一样。
	for _, line := range []string{
		"token: " + "glpat-" + "Sample1234567890AbCdEfGh",
		"registry = \"" + "npm_" + "Sample1234567890AbCdEfGhIjKl\"",
	} {
		if !scanFile(t, line+"\n") {
			t.Errorf("direct prefix rule must reject %q", line)
		}
	}
}

func TestDocumentedPlaceholderStillAllowed(t *testing.T) {
	// 全小写带下划线的示例值：既不匹配直规则体（要求 [a-z0-9]{20,}），也不该被
	// verify 判成凭据——否则示例文档会被整包拒收。
	doc := "token = \"" + "ghp_" + "placeholder_value_goes_here_in_docs" + "\"\n"
	if scanFile(t, doc) {
		t.Errorf("documented placeholder must stay uploadable: %q", strings.TrimSpace(doc))
	}
}
