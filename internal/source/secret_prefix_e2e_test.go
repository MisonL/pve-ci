package source

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 端到端钉住「已知前缀的凭据靠谁拦住」。**这份表是这个事实的唯一出处**（代码注释与
// CHANGELOG 只指向这里，不再各自重述——上一版三处重述里就有两处写错，见下）：
//
//	前缀          直规则体部（secretscan.go 行号）        含下划线的体部
//	ghp_          [a-z0-9]{20,}      (:162)               直规则不命中
//	github_pat_   [a-z0-9_]{20,}     (:163)               直规则命中
//	glpat-        [a-z0-9_-]{20,}    (:171)               直规则命中
//	npm_          [a-z0-9]{20,}      (:179)               直规则不命中
//	sk_live_      [a-z0-9]{16,}      (:204)               直规则不命中
//	dop_v1_       [a-z0-9]{20,}      (:213)               直规则不命中
//
// **大小写不是缺口**（我上一版把这句写反了，探针证伪）：直规则匹配的是 `canon` 视图
// （ASCII 小写 + Unicode 折叠，见 `normalizeWindow`），所以 `ghp_` + 24 位大写混排体
// 在**非敏感键名**下照样命中。让「直规则一定兜得住」这个二分不成立的是另外三件事：
// 体部字符类不允许下划线（上表）、长度门槛（`sk_live_` 要 16、`AIza` 要满 35）、
// 以及 `eyJ` 要求三段带点的形态。
//
// 结论按前缀分开：`github_pat_`/`glpat-` 这类形态直规则本来就能拦，credential 那次收口
// 对它们是**纵深防御**；`ghp_`/`npm_`/`sk_live_`/`dop_v1_` 一个下划线就把连续段截断、
// 直规则不命中，端到端只剩 verify 这一层——对它们是**真正的端到端修复**。
// 下面两个用例分别钉这两类。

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
	// 键名必须落在赋值规则的 needles 上（`access_token`/`github_token`）。早先用裸 `token`，
	// 那条规则根本不会被触发，本用例等于空过：无论 verify 判什么它都绿。反向护栏要钉的是
	// 「走到了 verify、而 verify 判它不是凭据」。
	doc := "access_token = \"" + "ghp_" + "placeholder_value_goes_here_in_docs" + "\"\n"
	if scanFile(t, doc) {
		t.Errorf("documented placeholder must stay uploadable (verify must not over-reach): %q", strings.TrimSpace(doc))
	}
}

// 前缀 + **体部含下划线**的形态，直规则覆盖得看具体前缀，别一概而论——
// 哪个前缀允许下划线见本文件开头那张表（唯一出处，此处不重抄，重抄就会漂）。
// 简言之：`ghp_`/`npm_`/`sk_live_`/`dop_v1_` 的体部不含 `_`，一个下划线就把连续段截断、
// 直规则**不命中**；`github_pat_`/`glpat-` 的体部允许 `_`，直规则照常命中。
//
// 后一类形态端到端只靠赋值型规则的 verify（`credential.LooksLikeCredential` →
// `prefixShaped`）拦住，而赋值型规则又只在键名是 `github_token`/`access_token`/
// `pveapitoken`/`pve_ci_token`/`bearer` 时触发。所以本用例钉的是**真实防线**：
// 2027-01-01 终审注入过「把 prefixShaped 整层摘掉」，全仓测试当时仍全绿——
// 也就是这层此前没有任何测试钉住，后人「简化」credential.go 会静默复活端到端漏判。
func TestUnderscoreBodyReliesOnVerifyLayer(t *testing.T) {
	for _, line := range []string{
		"access_token = \"" + "ghp_" + "sample_1234567890AbCdEfGH" + "\"",
		"github_token: \"" + "ghp_" + "Sample_1234567890AbCdEf" + "\"",
		"pve_ci_token = \"" + "npm_" + "sample_1234567890AbCdEfGh" + "\"",
	} {
		if !scanFile(t, line+"\n") {
			t.Errorf("verify layer must reject this end to end: %q", line)
		}
	}
	// 反向护栏（两条，都是有意不拦）：
	// 1) 全小写无数字的示例体 → 文档占位符，拦了就等于拒收正常文档；
	// 2) 同样的值出现在**没有赋值键名**的散文里 → 上传扫描不拦。真实 GitHub PAT
	//    的体部不含下划线，要覆盖散文形态就得对「任意前缀 + 任意上下文」判凭据，
	//    代价是大量正常文档被误杀。这条是有意取舍，写在这里防止被当成漏网。
	doc := "access_token = \"" + "ghp_" + "sample_value_goes_here_in_docs" + "\"\n"
	if scanFile(t, doc) {
		t.Errorf("all-lowercase documentation placeholder must stay uploadable: %q", strings.TrimSpace(doc))
	}
	prose := "note = \"ghp_" + "sample_1234567890AbCdEfGH" + "\"\n"
	if scanFile(t, prose) {
		t.Logf("非敏感键名也被拦（比预期更严，不算缺陷）：%q", strings.TrimSpace(prose))
	}
}
