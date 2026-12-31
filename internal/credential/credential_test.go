package credential

import "testing"

// LooksLikeCredential 是上传侧扫描的**放行**判定：返回 false 就等于「这不是凭据，可以上传」。
// 它此前没有任何测试，而它的占位符黑名单里有 todo/sample/dummy/example 这类常见词——
// 真凭据只要串里带这些子串就会被判成占位符直接放行，等于给漏判开了口子。
// 这里既钉住原有取舍（散文不能当真凭据），也钉住收紧后的下限：
// 带已知 token 前缀的值永远算凭据，不看占位符词。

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
		tok("sk-live-", "AbCdEfGhIjKlMnOpQrSt"),
		tok("AIzaSyA-", "AbCdEfGhIjKlMnOpQrStUvWxYz12345"),
		tok("eyJ", "hbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJBMTIzIn0.dBjftJeZ4CVPmB92K27uhbUJU1p1r"),
	}
	for _, v := range cases {
		if !LooksLikeCredential(v) {
			t.Errorf("known token prefix must count as a credential even with placeholder-looking text: %q", v)
		}
	}
}

// 带引号包裹的已知前缀同样要认（配置文件里几乎都是引号形态）。
func TestQuotedKnownPrefixStillCredential(t *testing.T) {
	if !LooksLikeCredential(`"` + tok("ghp_", "Ab3Cd4Ef5Gh6Ij7Kl8Mn9O") + `"`) {
		t.Fatal("quoted token with a known prefix must count as a credential")
	}
}
