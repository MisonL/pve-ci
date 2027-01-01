package credential

import "testing"

// LooksLikeCredential 是上传侧扫描的**放行**判定：返回 false 就等于「这不是凭据，可以上传」。
// 它此前没有任何测试，而它的占位符黑名单里有 todo/sample/dummy/example 这类常见词——
// 真凭据只要串里带这些子串就会被判成占位符直接放行，等于给漏判开了口子。
// 这里既钉住原有取舍（散文不能当真凭据），也钉住收紧后的下限：
// 带已知 token 前缀、且体部达到长度门槛的值一律算凭据，不看占位符词
// （`TokenPrefixRe` 要求 20/10 个字符起、`prefixShapeRe` 要求 16 个）。
// 不足长度的短体不算：真 token 不会那么短，而 `ghp_a` 这类散文里的引用要是也判凭据，
// 正常上传就会被误杀。

func TestShortValuesAreNotCredentials(t *testing.T) {
	for _, v := range []string{"", "Ab3Cd4", "123456789012345"} { // 15 字符：不到 16 的下限
		if LooksLikeCredential(v) {
			t.Errorf("len(%q)=%d must not count as a credential", v, len(v))
		}
	}
}

// 散文与普通标识符不算凭据——这是这条函数存在的理由（否则合法源码整包被拒）。
func TestProseAndIdentifiersAreNotCredentials(t *testing.T) {
	for _, v := range []string{
		"bearer tokens for authentication",
		"get_token_from_vault()",
		"lowercase_words_without_digits_or_uppercase_at_all",
	} {
		if LooksLikeCredential(v) {
			t.Errorf("must stay non-credential: %q", v)
		}
	}
}

func TestPlaceholdersAreNotCredentials(t *testing.T) {
	for _, v := range []string{
		"<YOUR_TOKEN_HERE>",
		"your_api_token_value_here",
		"EXAMPLEtokenVALUE123456",
		"CHANGEME_token_placeholder",
	} {
		if LooksLikeCredential(v) {
			t.Errorf("placeholder must not be treated as a real credential: %q", v)
		}
	}
}

func TestHighEntropyValuesAreCredentials(t *testing.T) {
	for _, v := range []string{
		"Ab3Cd4Ef5Gh6Ij7Kl8Mn9O",
		`"Zk9Qm2Vt7Lp4Rw8Ny3Bs"`, // 引号会被剥掉后判定
	} {
		if !LooksLikeCredential(v) {
			t.Errorf("must be treated as a credential: %q", v)
		}
	}
}

// 带已知前缀的假凭据一律运行时拼接：仓库约定测试夹具不写字面量（GitGuardian 不认
// .gitleaks.toml 的 allowlist，见 CONTRIBUTING），而这里必须测的就是「前缀 + 高熵体」
// 这一形态，所以把前缀与主体分开存、运行时相加。
func tok(prefix, body string) string { return prefix + body }

// 收紧点：已知前缀的 token 一律算凭据，哪怕值里混着占位符词。
// 这类值是「真实凭据被粘进了带示例字样的文件」的典型形态，放过去就是漏判。
func TestKnownTokenPrefixAlwaysCountsAsCredential(t *testing.T) {
	cases := []string{
		tok("ghp_", "Ab3Cd4Ef5Gh6Ij7Kl8Mn9O"),
		tok("ghp_", "sampleValue1234567890AbCdEf"),
		tok("github_pat_", "ABCDEFghijklMNOPqrstUVWX1234"),
		tok("xoxb-", "1234567890123-abcdefghijklmnopqrst"),
		tok("glpat-", "AbCdEfGhIjKlMnOpQrSt"),
		tok("npm_", "AbCdEfGhIjKlMnOpQrStUvWx"),
		tok("sk_live_", "AbCdEfGhIjKlMnOpQrSt"),
		tok("sk-ant-", "AbCdEfGhIjKlMnOpQrStUvWx"),
		tok("AIzaSyA-", "AbCdEfGhIjKlMnOpQrStUvWxYz12345"),
		tok("eyJ", "hbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJBMTIzIn0.dBjftJeZ4CVPmB92K27uhbUJU1p1r"),
	}
	for _, v := range cases {
		if !LooksLikeCredential(v) {
			t.Errorf("known token prefix must count as a credential even with placeholder-looking text: %q", v)
		}
	}
}

// 边界（评审+Sourcery 独立指出）：`\b` 与固定体长挡不住尾部下划线、变体后缀这类形态，
// 例如 `ghp_` 后接高熵体再跟一个下划线（尾随 `_` 让 `\b` 不成立），或 `ghp_` 后接更长的
// 下划线混合体。这类值不能退回占位符词判定——所以除了正则，还按「含已知前缀字面量」兜底。
func TestKnownPrefixWithTrailingUnderscoreCounts(t *testing.T) {
	edge := []string{
		tok("ghp_", "Ab3Cd4Ef5Gh6Ij7Kl8Mn9O") + "_",
		tok("github_pat_", "11AbCdEfGhIjKlMnOp_1QrStUvWxYz"),
		tok("npm_", "AbCdEfGhIjKlMnOpQrStUvWx") + "_rotating",
		tok("AIzaSyA-", "AbCdEfGhIjKlMnOpQrStUvWxYz12345_extension"),
	}
	for _, v := range edge {
		if !LooksLikeCredential(v) {
			t.Errorf("token-shaped value with a known prefix must not fall back to placeholder rules: %q", v)
		}
	}
}

// `prefixShaped` 唯一不可替代的那部分：**体部含下划线，而该前缀的直规则体部不允许下划线**。
// `github_pat_` 不行（它的直规则体部是 `[a-z0-9_]{20,}`，本来就能命中，测不出这一层），
// `ghp_`/`npm_`/`sk_live_` 才是——它们的直规则体部不允许下划线（`ghp_`/`npm_` 要 20 个
// 连续字符、`sk_live_` 要 16 个；具体字符类与行号见 `internal/source/secret_prefix_e2e_test.go`
// 文件头那张表，本文件只指向它），一个下划线就把连续段截断。
// 摘掉 `prefixShaped` 后本用例必须变红（2027-01-01 注入验证过），端到端侧同形态由
// `internal/source/secret_prefix_e2e_test.go` 钉住。
func TestPrefixShapeIsTheOnlyLayerForUnderscoredBodies(t *testing.T) {
	for _, v := range []string{
		tok("ghp_", "sample_1234567890AbCdEfGH"),
		tok("npm_", "sample_1234567890AbCdEfGh"),
		tok("sk_live_", "sample_1234567890AbCdEf"),
	} {
		if !LooksLikeCredential(v) {
			t.Errorf("prefix + underscored high-entropy body must count as credential: %q", v)
		}
	}
}

// 反向护栏：前缀兜底只认「前缀 + 高熵体」。全小写的文档占位符哪怕带真前缀也不算凭据，
// 否则示例文档与配置模板会被整包拒收（这条下限在收紧前后都必须成立）。
func TestPlainProseStillNotCredential(t *testing.T) {
	for _, v := range []string{
		"ghp_placeholder_token_value_goes_here",
		"npm_package_registry_example_doc_text",
	} {
		if LooksLikeCredential(v) {
			t.Errorf("documented placeholder must stay non-credential: %q", v)
		}
	}
	// 记一笔既有行为（不是本次改动引入的）：`glpat-`、`AIza` 这类直规则体部本身就允许
	// 下划线（`[A-Za-z0-9_-]{20,}` / `{35,}`），也不要求大小写混排，所以「`glpat-` + 一串
	// 小写含下划线」在收紧前后都算凭据。本次不给「带下划线的小写体」开豁免——
	// 把已知前缀的长串当凭据是安全侧，开豁免会同时削弱这些直规则。
}

// 带引号包裹的已知前缀同样要认（配置文件里几乎都是引号形态）。
func TestQuotedKnownPrefixStillCredential(t *testing.T) {
	if !LooksLikeCredential(`"` + tok("ghp_", "Ab3Cd4Ef5Gh6Ij7Kl8Mn9O") + `"`) {
		t.Fatal("quoted token with a known prefix must count as a credential")
	}
}
