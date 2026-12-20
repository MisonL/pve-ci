package archive

import (
	"strings"
	"testing"
)

// 脱敏词表必须与源码扫描器（internal/source）同口径：扫描器当凭据拦下的东西，
// 脱敏不能放过——否则凭据原样进归档、SQLite 与 /logs、/artifacts 出口。
// 此前扫描器认 sk_live_/glpat-/npm_/dop_v1_/AIza，脱敏不认；脱敏的键名规则又只认
// 以 token/password/passwd/secret/api_key 结尾的键名，aws_secret_access_key、
// private_key、encryption_key 一路放行。
func TestRedactCoversScannerTokenPrefixes(t *testing.T) {
	cases := []struct{ in, secret string }{
		{"STRIPE_KEY=sk_live_" + strings.Repeat("a", 20) + "\n", "sk_live_"},
		{"token = rk_live_" + strings.Repeat("b", 20) + "\n", "rk_live_"},
		{"gitlab = glpat-" + strings.Repeat("c", 24) + "\n", "glpat-"},
		{"npm = npm_" + strings.Repeat("d", 24) + "\n", "npm_"},
		{"do = dop_v1_" + strings.Repeat("e", 24) + "\n", "dop_v1_"},
		{"google = AIza" + strings.Repeat("f", 35) + "\n", "AIza"},
	}
	for _, c := range cases {
		out := string(Redact([]byte(c.in)))
		if strings.Contains(out, c.secret) {
			t.Fatalf("redact(%q) = %q leaks %q", c.in, out, c.secret)
		}
	}
}

// 键名像凭据的形态都要脱敏（文本与 JSON 键名两种）。
func TestRedactCredentialShapedKeyNames(t *testing.T) {
	secret := strings.Repeat("A1b2", 10) // 40 位混合大小写+数字
	cases := []struct{ in, secret string }{
		{"AWS_SECRET_ACCESS_KEY=" + secret + "\n", secret},
		{"aws_secret_access_key: " + secret + "\n", secret},
		{"PRIVATE_KEY=" + secret + "\n", secret},
		{"ENCRYPTION_KEY=" + secret + "\n", secret},
		{"STRIPE_KEY=" + secret + "\n", secret},
		{"SIGNING_KEY=" + secret + "\n", secret},
		{"PASSPHRASE=" + secret + "\n", secret},
		{"credentials=" + secret + "\n", secret},
		{"PWD=" + secret + "\n", secret},
		{"basic_auth=" + secret + "\n", secret},
		{"SESSION_KEY=" + secret + "\n", secret},
	}
	for _, c := range cases {
		out := string(Redact([]byte(c.in)))
		if strings.Contains(out, c.secret) {
			t.Fatalf("redact(%q) leaks %q", c.in, c.secret)
		}
	}
	out := string(Redact([]byte(`{"aws_secret_access_key":"` + secret + `","privateKey":"` + secret + `","safe":"ok"}`)))
	if strings.Contains(out, secret) {
		t.Fatalf("json credential-shaped keys leaked: %s", out)
	}
	if !strings.Contains(out, `"safe":"ok"`) {
		t.Fatalf("non-secret field damaged: %s", out)
	}
}

// 非凭据字段不能被误伤：缓存身份键（preKey/fullKey）与幂等键不是凭据。
func TestRedactKeepsNonCredentialKeyFields(t *testing.T) {
	in := `{"preKey":"abc","fullKey":"def","idempotency_key":"ghi","cache_key":"jkl","safe":"ok"}`
	out := string(Redact([]byte(in)))
	for _, keep := range []string{"abc", "def", "ghi", "jkl"} {
		if !strings.Contains(out, keep) {
			t.Fatalf("redact damaged non-credential field %q: %s", keep, out)
		}
	}
}
