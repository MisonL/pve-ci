package source

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/testutil"
)

// 每条扫描规则都必须有正样本（拼出来的假凭据，源码里不出现连续可被密钥扫描命中的字面量），
// 防止改规则或预筛字面量时某条规则悄悄失效。
func TestSecretPatternsMatchSamples(t *testing.T) {
	samples := map[string]string{
		"pem-private-key":            pemFixture("RSA PRIVATE KEY-----", "AAA"),
		"pve-token-assignment":       "PVEAPIToken=" + "Ab3Cd4Ef5Gh6Ij7Kl8" + "\n",
		"token-assignment":           "access_token=" + "Ab3Cd4Ef5Gh6Ij7Kl8" + "\n",
		"bearer-token":               "Authorization: Bearer " + "Ab3Cd4Ef5Gh6Ij7Kl8" + "\n",
		"aws-access-key-id":          "AKIA" + "ABCDEFGHIJKLMNOP\n",
		"github-token":               "ghp_" + strings.Repeat("a", 20) + "\n",
		"gitlab-token":               "glpat-" + strings.Repeat("a", 20) + "\n",
		"npm-token":                  "npm_" + strings.Repeat("a", 20) + "\n",
		"slack-token":                "xoxb-" + strings.Repeat("T", 12) + "\n",
		"anthropic-or-openai-key":    "sk-ant-" + strings.Repeat("k", 10) + "\n",
		"stripe-key":                 "sk_" + "live_" + strings.Repeat("a", 16) + "\n",
		"digitalocean-token":         "dop_v1_" + strings.Repeat("a", 20) + "\n",
		"google-api-key":             "AI" + "za" + strings.Repeat("a", 35) + "\n",
		"aws-secret-access-key":      "AWS_SECRET_" + "ACCESS_KEY=" + strings.Repeat("a", 40) + "\n",
		"jwt":                        "ey" + "JhbGciOiJIUzI1NiJ9.eyJzdWIiOiIx.c2lnbmF0dXJl\n",
		"database-connection-string": "post" + "gres://user:pass@db.example/x\n",
	}
	if len(samples) != len(secretPatterns) {
		t.Fatalf("samples=%d rules=%d: every rule needs a positive sample", len(samples), len(secretPatterns))
	}
	for _, p := range secretPatterns {
		body, ok := samples[p.kind]
		if !ok {
			t.Fatalf("rule %q has no positive sample", p.kind)
		}
		f := testutil.MkTarBody(t, "s", body)
		got, err := findSecret(context.Background(), f)
		if err != nil {
			t.Fatalf("%s: %v", p.kind, err)
		}
		if got == nil || got.kind != p.kind {
			t.Fatalf("%s: got %+v, want kind %s", p.kind, got, p.kind)
		}
	}
}

// 性能回归守卫：修复前 8MiB 干净语料要扫 ~17s（16 条 (?i) 正则反复扫全窗口），
// 256MiB 上传会把请求处理拖到分钟级。干净语料 4MiB 必须在 5s 内扫完（修复后 ~0.1s）。
func TestSecretScanOnCleanCorpusIsFast(t *testing.T) {
	p := filepath.Join(t.TempDir(), "big.tar")
	line := strings.Repeat("the quick brown fox jumps over the lazy dog 0123456789 abcdefghijklmnopqrstuvwxyz\n", 4)
	var sb strings.Builder
	for sb.Len() < 4<<20 {
		sb.WriteString(line)
	}
	if err := os.WriteFile(p, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	m, err := findSecret(context.Background(), p)
	if err != nil || m != nil {
		t.Fatalf("findSecret: %v %v", m, err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("clean 4MiB corpus took %s; secret scan regressed (target < 5s)", d)
	}
}
