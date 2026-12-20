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
	if len(samples) != len(secretRules) {
		t.Fatalf("samples=%d rules=%d: every rule needs a positive sample", len(samples), len(secretRules))
	}
	for _, r := range secretRules {
		body, ok := samples[r.kind]
		if !ok {
			t.Fatalf("rule %q has no positive sample", r.kind)
		}
		f := testutil.MkTarBody(t, "s", body)
		got, err := findSecret(context.Background(), f)
		if err != nil {
			t.Fatalf("%s: %v", r.kind, err)
		}
		if got == nil || got.kind != r.kind {
			t.Fatalf("%s: got %+v, want kind %s", r.kind, got, r.kind)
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

// 性能回归守卫（needle 密集形态）：这是比干净语料更坏的真实形态——
// 源码里反复出现凭据样式的前缀（ghp_ / AKIA / npm_ …）但都不构成命中。
//
// 旧实现：每条 (?i) 正则把整个窗口重扫一遍，命中 needle 的窗口要跑满 16 条正则，
// 1MiB≈1.2s、256MiB≈312s CPU，请求处理被拖到分钟级。
//
// 现在：规则写成字面前缀形态，RE2 走 memchr 级快扫；needle 预筛用一遍 Aho-Corasick
// 自动机。语料约 2.1MiB（20000 组 × 4 行），必须在 3s 内扫完（实测 ~0.3s）。
//
// 这个语料同时钉住「候选命中但被左守卫否决」这条路径不会退化成平方级：
// 旧实现里每次否决都要把剩余窗口重扫一遍。
func TestSecretScanOnNeedleDenseCorpusIsFast(t *testing.T) {
	p := filepath.Join(t.TempDir(), "dense.tar")
	var sb strings.Builder
	// 每条规则的 needle 都出现，但后面跟的是短值，都不构成命中。
	for i := 0; i < 20000; i++ {
		sb.WriteString("xghp_" + strings.Repeat("a", 20) + "\n")
		sb.WriteString("xakia" + strings.Repeat("A", 16) + "\n")
		sb.WriteString("xnpm_" + strings.Repeat("a", 20) + "\n")
		sb.WriteString("xeyj" + strings.Repeat("a", 12) + "." + strings.Repeat("a", 12) + "\n")
	}
	if err := os.WriteFile(p, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	m, err := findSecret(context.Background(), p)
	if err != nil || m != nil {
		t.Fatalf("findSecret: %v %v", m, err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("needle-dense 8MiB corpus took %s; secret scan regressed (target < 3s)", d)
	}
}
