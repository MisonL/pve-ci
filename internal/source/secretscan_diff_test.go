package source

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/testutil"
)

// 差分测试：新匹配器与重构前的实现逐条对比，证明语义没有漂移。
//
// 这里的 legacy 实现是从重构前的源码原样抄过来的（规则表、正则、needle 预筛、
// 分块扫描逻辑都未改动），是本次重构的判定基准。规则表一旦改动，必须同步
// 这里的对照语料。

// legacyPattern 是重构前的规则表形态。
type legacyPattern struct {
	kind    string
	re      *regexp.Regexp
	needles []string
	verify  func(submatch []string) bool
}

// legacySecretPatterns 是重构前的 16 条规则，逐条抄自重构前的源码。
var legacySecretPatterns = []legacyPattern{
	{kind: "pem-private-key", re: regexp.MustCompile(`(?i)-----begin (?:openssh |rsa |ec |dsa |encrypted )?private key-----|-----begin pgp private key block-----`),
		needles: []string{"private key"}},
	{kind: "pve-token-assignment",
		re:      regexp.MustCompile(`(?i)\b(?:pveapitoken|pve_ci_token)\s*[:=]\s*["']?([^\s"',;]{8,})`),
		needles: []string{"pveapitoken", "pve_ci_token"},
		verify:  verifyCredentialValue},
	{kind: "token-assignment",
		re:      regexp.MustCompile(`(?i)\b(?:github_token|access_token)\s*[:=]\s*["']?([^\s"',;]{8,})`),
		needles: []string{"github_token", "access_token"},
		verify:  verifyCredentialValue},
	{kind: "bearer-token",
		re:      regexp.MustCompile(`(?i)(?:authorization\s*:\s*)?bearer\s+([^\s"',;]{6,})`),
		needles: []string{"bearer"},
		verify:  verifyCredentialValue},
	{kind: "aws-access-key-id", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:akia|asia)[a-z0-9]{16}(?:$|[^a-z0-9])`),
		needles: []string{"akia", "asia"}},
	{kind: "github-token", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(?:ghp_[a-z0-9]{20,}|github_pat_[a-z0-9_]{20,})(?:$|[^a-z0-9_])`),
		needles: []string{"ghp_", "github_pat_"}},
	{kind: "gitlab-token", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])glpat-[a-z0-9_-]{20,}(?:$|[^a-z0-9_-])`),
		needles: []string{"glpat-"}},
	{kind: "npm-token", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])npm_[a-z0-9]{20,}(?:$|[^a-z0-9])`),
		needles: []string{"npm_"}},
	{kind: "slack-token", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])xox[abpr]-[a-z0-9-]{10,}(?:$|[^a-z0-9-])`),
		needles: []string{"xox"}},
	{kind: "anthropic-or-openai-key", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])sk-(?:ant|proj)-[a-z0-9_-]{8,}(?:$|[^a-z0-9_-])`),
		needles: []string{"sk-ant-", "sk-proj-"}},
	{kind: "stripe-key", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(?:sk|rk)_live_[a-z0-9]{16,}(?:$|[^a-z0-9])`),
		needles: []string{"sk_live_", "rk_live_"}},
	{kind: "digitalocean-token", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])dop_v1_[a-z0-9]{20,}(?:$|[^a-z0-9])`),
		needles: []string{"dop_v1_"}},
	{kind: "google-api-key", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_-])AIza[a-z0-9_-]{35}(?:$|[^a-z0-9_-])`),
		needles: []string{"aiza"}},
	{kind: "aws-secret-access-key", re: regexp.MustCompile(`(?i)\b(?:aws[_-]?secret(?:[_-]?access)?[_-]?key|secret[_-]?access[_-]?key)\s*[:=]\s*["']?[a-z0-9+/]{40}(?:={0,2})?(?:$|[^a-z0-9+/=])`),
		needles: []string{"aws_secret", "aws-secret", "awssecret", "secret_access", "secret-access", "secretaccess"}},
	{kind: "jwt", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])eyj[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+(?:$|[^a-z0-9_])`),
		needles: []string{"eyj"}},
	{kind: "database-connection-string", re: regexp.MustCompile(`(?i)\b(?:postgres(?:ql)?|mysql|mariadb|mongodb(?:\+srv)?|redis|rediss|amqp|amqps|mssql|sqlserver|cassandra|memcached|nats|kafka):\/\/(?:[^\/\s:@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`),
		needles: []string{"postgres://", "postgresql://", "mysql://", "mariadb://", "mongodb://", "mongodb+srv://", "redis://", "rediss://", "amqp://", "amqps://", "mssql://", "sqlserver://", "cassandra://", "memcached://", "nats://", "kafka://"}},
}

// legacyFindSecret 是重构前的扫描实现，原样抄来作对照基准。
func legacyFindSecret(ctx context.Context, path string) (*secretMatch, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const chunk = 1 << 20
	const overlap = 1 << 16
	buf := make([]byte, chunk)
	win := make([]byte, 0, chunk+overlap)
	lower := make([]byte, chunk+overlap)
	var windowOffset int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			win = append(win, buf[:n]...)
			hayLower := asciiLower(lower[:len(win)], win)
			hay := string(win)
			for _, p := range legacySecretPatterns {
				if !legacyHasNeedle(hayLower, p.needles) {
					continue
				}
				for _, loc := range p.re.FindAllStringSubmatchIndex(hay, -1) {
					if p.verify != nil && !p.verify(submatchOf(hay, loc)) {
						continue
					}
					return &secretMatch{kind: p.kind, offset: windowOffset + int64(loc[0])}, nil
				}
			}
			if len(win) > overlap {
				drop := len(win) - overlap
				windowOffset += int64(drop)
				win = win[drop:]
			}
		}
		if rerr != nil {
			if rerr.Error() == "EOF" {
				return nil, nil
			}
			return nil, rerr
		}
	}
}

// legacyHasNeedle 是重构前的 needle 预筛，原样抄来。
func legacyHasNeedle(hayLower string, needles []string) bool {
	if len(needles) == 0 {
		return true
	}
	for _, nd := range needles {
		if strings.Contains(hayLower, nd) {
			return true
		}
	}
	return false
}

// secretScanDiffCorpus 是差分语料：既有应当命中的正样本，也有各类近似负样本
// （大小写、边界字符、长度差一点、散文）。
func secretScanDiffCorpus() []string {
	a20 := strings.Repeat("a", 20)
	a16 := strings.Repeat("a", 16)
	a12 := strings.Repeat("a", 12)
	a40 := strings.Repeat("A", 40)
	return []string{
		// 正样本：每条规则各一个。
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEow\n",
		"-----BEGIN OPENSSH PRIVATE KEY-----\nx\n",
		"-----BEGIN EC PRIVATE KEY-----\nx\n",
		"-----BEGIN DSA PRIVATE KEY-----\nx\n",
		"-----BEGIN ENCRYPTED PRIVATE KEY-----\nx\n",
		"-----BEGIN PGP PRIVATE KEY BLOCK-----\nx\n",
		"PVEAPIToken=" + fakeCredential() + "\n",
		"PVE_CI_TOKEN=" + fakeCredential() + "\n",
		"github_token=" + fakeCredential() + "\n",
		"access_token=" + fakeCredential() + "\n",
		"Authorization: Bearer " + fakeCredential() + "\n",
		"bearer " + fakeCredential() + "\n",
		"AKIAABCDEFGHIJKLMNOP\n",
		"ASIAABCDEFGHIJKLMNOP\n",
		"ghp_" + a20 + "\n",
		"github_pat_" + a20 + "\n",
		"glpat-" + a20 + "\n",
		"npm_" + a20 + "\n",
		"xoxb-" + a12 + "\n",
		"sk-ant-" + a12 + "\n",
		"sk-proj-" + a12 + "\n",
		"sk_live_" + a16 + "\n",
		"rk_live_" + a16 + "\n",
		"dop_v1_" + a20 + "\n",
		"AIza" + strings.Repeat("a", 35) + "\n",
		"aws_secret_access_key=" + a40 + "\n",
		"aws_secret_key=" + a40 + "\n",
		"eyJ" + a12 + "." + a12 + "." + a12 + "\n",
		"postgres://user:pass@db.example.test/app\n",
		"postgresql://user:pass@db.example.test/app\n",
		"mysql://user:pass@db.example.test/app\n",
		"mariadb://user:pass@db.example.test/app\n",
		"mongodb://user:pass@db.example.test/app\n",
		"mongodb+srv://user:pass@db.example.test/app\n",
		"redis://:pass@cache.example.test/0\n",
		"rediss://user:pass@cache.example.test/0\n",
		"amqp://user:pass@queue.example.test/vhost\n",
		"amqps://user:pass@queue.example.test/vhost\n",
		"mssql://user:pass@db.example.test/app\n",
		"sqlserver://user:pass@db.example.test/app\n",
		"cassandra://user:pass@db.example.test/app\n",
		"memcached://user:pass@cache.example.test/0\n",
		"nats://user:pass@msg.example.test/app\n",
		"kafka://user:pass@broker.example.test/app\n",

		// 负样本与近似样本。
		"",
		"plain text without any credential\n",
		"This is an ordinary English sentence about a bearer bond.\n",
		"module github.com/example/demo\n",
		"00000000-0000-4000-8000-000000000000\n",
		"glpat-short\n",
		"npm_short\n",
		"sk-demo-short\n",
		"xoxb-nothing\n",
		"random=" + a40 + "\n",
		"AKIA-not-an-access-key-id\n",
		"eyJ-not-a-jwt\n",
		"postgres://db.example.test/app\n",
		"https://user:pass@example.test/path\n",
		"// This API uses bearer tokens for authentication.\n",
		"access_token = get_token()\n",
		"github_token = os.environ['GITHUB_TOKEN']\n",
		"PVEAPIToken = PVEAPIToken\n",
		"PVE_CI_TOKEN = PVE_CI_TOKEN\n",
		"Authorization: Bearer <your-token-here>\n",
		"# bearer tokens are issued by the identity provider\n",
		"ghp_" + strings.Repeat("a", 19) + "\n",
		"AKIA" + strings.Repeat("A", 15) + "\n",
		"xghp_" + a20 + "\n",                     // 前一个字符是词字符：不该命中
		"xakia" + strings.Repeat("A", 16) + "\n", // 前一个字符是词字符：不该命中
		"ghp_" + a20 + "x\n",                     // 尾部是词字符：不该命中
		"akia" + strings.Repeat("A", 16) + "_\n", // 尾部是下划线：不该命中
		"-----BEGIN PUBLIC KEY-----\n",
		"aws_secret_access_key=" + strings.Repeat("A", 39) + "\n",
		"sk_test_" + strings.Repeat("a", 24) + "\n",
		"dop_v1_" + strings.Repeat("a", 19) + "\n",
		"AIza" + strings.Repeat("a", 34) + "\n",
		"xoxs-" + strings.Repeat("a", 20) + "\n",
		"glpat-" + strings.Repeat("a", 19) + "\n",
		"sk-demo-" + strings.Repeat("a", 20) + "\n",
		"eyJ" + a12 + "." + a12 + "\n",

		// 大小写变体：旧实现是 (?i)，新实现跑在小写化窗口上，两者都应命中。
		"GHP_" + strings.ToUpper(a20) + "\n",
		"Akia" + strings.Repeat("A", 16) + "\n",
		"Xoxb-" + strings.ToUpper(a12) + "\n",
		"AIZA" + strings.Repeat("A", 35) + "\n",
		"SK_LIVE_" + strings.ToUpper(a16) + "\n",
		"POSTGRES://user:pass@db.example.test/app\n",

		// Unicode 折叠：'s' 的长 s（U+017F）与 'k' 的开尔文符号（U+212A）
		// 在 Go 的 (?i) 下等价于 s/k。前者紧贴凭据时旧守卫的字符类会排除它
		// （不该命中），后者作为前缀的一部分应能命中。
		"ſghp_" + a20 + "\n",      // 折叠成 s，但守卫字符类排除它：不该命中
		"K" + "ghp_" + a20 + "\n", // 折叠成 k：不影响 ghp_ 前缀
		"ghp_" + a20 + "ſ\n",      // 尾部折叠字符：旧右守卫排除它：不该命中

		// 多字节守卫字符：旧实现报出的偏移是「整个匹配的起点」，
		// 守卫吃掉的是一个字符（可能多字节），偏移要退回整个字符而不是一个字节。
		// 这里守卫字符必须紧贴凭据，中间不能有空格，否则被守卫吃掉的是空格。
		"éghp_" + a20 + "\n",
		"éAKIA" + strings.Repeat("A", 16) + "\n",
		"xxéghp_" + a20 + "\n",

		// 边界位置：紧邻窗口起止。
		"ghp_" + a20,
		"ghp_" + a20 + "\n",
	}
}

// secretScanDiffTest 逐条对比新旧实现的判定结果。
// 新实现不得比旧实现多报或少报：多报会误拒合法源码，少报会漏掉真凭据。
func secretScanDiffTest(t *testing.T, body string) {
	t.Helper()
	path := testutil.MkTarBody(t, "s", body)
	old, err := legacyFindSecret(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := findSecret(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case old == nil && got == nil:
		return
	case old == nil && got != nil:
		t.Fatalf("new scanner reports %q at %d but legacy found nothing\nbody=%q", got.kind, got.offset, body)
	case old != nil && got == nil:
		t.Fatalf("legacy reports %q at %d but new scanner found nothing\nbody=%q", old.kind, old.offset, body)
	case old.kind != got.kind:
		t.Fatalf("kind mismatch: legacy=%q new=%q\nbody=%q", old.kind, got.kind, body)
	case old.offset != got.offset:
		t.Fatalf("offset mismatch: legacy=%d new=%d\nbody=%q", old.offset, got.offset, body)
	}
}

func TestSecretScanMatchesLegacySemantics(t *testing.T) {
	for _, body := range secretScanDiffCorpus() {
		t.Run(body[:min(len(body), 40)], func(t *testing.T) {
			secretScanDiffTest(t, body)
		})
	}
}

// FuzzSecretScanMatchesLegacy 对随机变异输入做新旧实现差分。
// 种子是上面的正/负样本与对抗形态；`go test -fuzz=FuzzSecretScanMatchesLegacy`
// 可以继续变异寻找语义漂移（多报、少报、偏移/类型不一致都算失败）。
func FuzzSecretScanMatchesLegacy(f *testing.F) {
	for _, s := range secretScanDiffCorpus() {
		f.Add(s)
	}
	f.Add("xeyja.b.c!xeyja.b.c!")
	f.Add("\u017fK\u017fK GHP_" + strings.Repeat("A", 24) + "x")
	f.Add("----------BEGIN PRIVATE KEY-----")
	f.Fuzz(func(t *testing.T, body string) {
		secretScanDiffTest(t, body)
	})
}

// TestSecretScanDiffAtChunkBoundary 在块边界附近对比新旧实现：
// 跨块的凭据两版都必须检出。
func TestSecretScanDiffAtChunkBoundary(t *testing.T) {
	for _, off := range []int{1 << 20, (1 << 20) - 512, (1 << 20) - 8} {
		body := strings.Repeat("x", off) + "ghp_" + strings.Repeat("a", 25) + "\n"
		secretScanDiffTest(t, body)
	}
}

// TestSecretScanEveryRuleHasPositiveSample 每条规则都要有正样本，
// 防止改规则时某条规则悄悄失效。
func TestSecretScanEveryRuleHasPositiveSample(t *testing.T) {
	samples := map[string]string{
		"pem-private-key":            "-----BEGIN RSA PRIVATE KEY-----\nMIIEow\n",
		"pve-token-assignment":       "PVEAPIToken=" + fakeCredential() + "\n",
		"token-assignment":           "access_token=" + fakeCredential() + "\n",
		"bearer-token":               "Authorization: Bearer " + fakeCredential() + "\n",
		"aws-access-key-id":          "AKIAABCDEFGHIJKLMNOP\n",
		"github-token":               "ghp_" + strings.Repeat("a", 20) + "\n",
		"gitlab-token":               "glpat-" + strings.Repeat("a", 20) + "\n",
		"npm-token":                  "npm_" + strings.Repeat("a", 20) + "\n",
		"slack-token":                "xoxb-" + strings.Repeat("T", 12) + "\n",
		"anthropic-or-openai-key":    "sk-ant-" + strings.Repeat("k", 10) + "\n",
		"stripe-key":                 "sk_live_" + strings.Repeat("a", 16) + "\n",
		"digitalocean-token":         "dop_v1_" + strings.Repeat("a", 20) + "\n",
		"google-api-key":             "AIza" + strings.Repeat("a", 35) + "\n",
		"aws-secret-access-key":      "aws_secret_access_key=" + strings.Repeat("a", 40) + "\n",
		"jwt":                        "eyJ" + strings.Repeat("A", 8) + "." + strings.Repeat("B", 8) + "." + strings.Repeat("C", 8) + "\n",
		"database-connection-string": "postgres://user:pass@db.example.test/app\n",
	}
	if len(samples) != len(secretRules) {
		t.Fatalf("samples=%d rules=%d: every rule needs a positive sample", len(samples), len(secretRules))
	}
	for _, r := range secretRules {
		body, ok := samples[r.kind]
		if !ok {
			t.Fatalf("rule %q has no positive sample", r.kind)
		}
		path := testutil.MkTarBody(t, "s", body)
		got, err := findSecret(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		if got == nil || got.kind != r.kind {
			t.Fatalf("%s: got %+v, want kind %s", r.kind, got, r.kind)
		}
	}
}

// TestSecretScanBudgetRejectsExcessiveWork 预算用尽时必须失败关闭：
// 快照不能被接受（扫描没跑完就不能说它干净）。
func TestSecretScanBudgetRejectsExcessiveWork(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.bin")
	body := strings.Repeat("x", 4<<20)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// 预算设成 1µs 估算 CPU：扫描必然超限。
	if _, err := findSecretBudgeted(context.Background(), f, &scanBudget{maxNs: 1 << 10}); !errors.Is(err, ErrScanBudgetExceeded) {
		t.Fatalf("expected ErrScanBudgetExceeded, got %v", err)
	}
}
