package source

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/testutil"
)

func assertSecretScan(t *testing.T, body string, want bool) {
	t.Helper()
	path := testutil.MkTarBody(t, "fixture.txt", body)
	ok, err := scanSecrets(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if ok != want {
		t.Fatalf("scanSecrets(%q) = %v, want %v", body, ok, want)
	}
}

func TestScanSecretsCoversCommonCredentialShapes(t *testing.T) {
	cases := map[string]string{
		"gitlab-pat":              "GITLAB_TOKEN=glpat-" + strings.Repeat("A", 20),
		"github-pat":              "GITHUB_TOKEN=github_pat_" + strings.Repeat("A", 20),
		"npm-token":               "NPM_TOKEN=npm_" + strings.Repeat("A", 24),
		"stripe-secret":           "STRIPE_KEY=sk_live_" + strings.Repeat("A", 24),
		"stripe-restricted":       "STRIPE_KEY=rk_live_" + strings.Repeat("A", 24),
		"slack-bot":               "SLACK_TOKEN=xoxb-" + strings.Repeat("A", 20),
		"slack-user":              "SLACK_TOKEN=xoxp-" + strings.Repeat("A", 20),
		"slack-app":               "SLACK_TOKEN=xoxa-" + strings.Repeat("A", 20),
		"slack-refresh":           "SLACK_TOKEN=xoxr-" + strings.Repeat("A", 20),
		"digitalocean":            "DIGITALOCEAN_TOKEN=dop_v1_" + strings.Repeat("A", 24),
		"google-api-key":          "GOOGLE_API_KEY=AIza" + strings.Repeat("A", 35),
		"aws-access-key":          "AWS_ACCESS_KEY_ID=AKIA" + strings.Repeat("A", 16),
		"aws-session-key":         "AWS_ACCESS_KEY_ID=ASIA" + strings.Repeat("A", 16),
		"aws-secret-key":          "aws_secret_access_key=" + strings.Repeat("A", 40),
		"jwt":                     "AUTH_TOKEN=eyJ" + strings.Repeat("A", 18) + "." + strings.Repeat("B", 12) + "." + strings.Repeat("C", 12),
		"postgres-password":       "postgres://user:" + strings.Repeat("A", 8) + "@db.example.test/app",
		"postgres-empty-password": "postgres://user:@db.example.test/app",
		"mysql-password":          "mysql://user:" + strings.Repeat("A", 8) + "@db.example.test/app",
		"mongodb-password":        "mongodb://user:" + strings.Repeat("A", 8) + "@db.example.test/app",
		"redis-password":          "redis://:" + strings.Repeat("A", 8) + "@cache.example.test/0",
		"amqp-password":           "amqp://user:" + strings.Repeat("A", 8) + "@queue.example.test/vhost",
		"access-token-assignment": "access_token=" + strings.Repeat("A", 16),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			assertSecretScan(t, body, true)
		})
	}
}

func TestScanSecretsDoesNotFlagBenignCredentialLookalikes(t *testing.T) {
	cases := []string{
		"This is an ordinary English sentence about a bearer bond.",
		"module github.com/example/demo\n",
		"require github.com/example/demo v1.2.3\n",
		"00000000-0000-4000-8000-000000000000",
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB",
		"glpat-short",
		"npm_short",
		"sk-demo-short",
		"xoxb-nothing",
		"random=" + strings.Repeat("A", 40),
		"AKIA-not-an-access-key-id",
		"eyJ-not-a-jwt",
		"postgres://db.example.test/app",
		"https://user:pass@example.test/path",
	}
	for _, body := range cases {
		t.Run(body, func(t *testing.T) {
			assertSecretScan(t, body, false)
		})
	}
}

func TestAWSSecretKeyRequiresAssignmentContext(t *testing.T) {
	assertSecretScan(t, strings.Repeat("A", 40), false)
	assertSecretScan(t, "value="+strings.Repeat("A", 40), false)
	assertSecretScan(t, "aws_secret_access_key="+strings.Repeat("A", 39), false)
	assertSecretScan(t, "aws_secret_access_key="+strings.Repeat("A", 40), true)
	assertSecretScan(t, "aws_secret_key="+strings.Repeat("A", 40), true)
}

func TestEverySecretPatternHasPositiveAndNegativeExample(t *testing.T) {
	examples := map[string][2]string{
		"pem-private-key": {
			pemFixture("RSA PRIVATE KEY-----", "AAA"),
			"-----BEGIN PUBLIC KEY-----",
		},
		"pve-token-assignment": {
			"PVEAPIToken=root@pam!ci=AAAA",
			"PVE_API_TOKEN_NAME=AAAA",
		},
		"token-assignment": {
			"github_token=" + strings.Repeat("A", 16),
			"github_tokens=AAAA",
		},
		"bearer-token": {
			"Authorization: Bearer " + strings.Repeat("A", 16),
			"bearer bond",
		},
		"aws-access-key-id": {
			"AKIA" + strings.Repeat("A", 16),
			"AKIA" + strings.Repeat("A", 15),
		},
		"github-token": {
			"ghp_" + strings.Repeat("A", 20),
			"ghp_" + strings.Repeat("A", 19),
		},
		"gitlab-token": {
			"glpat-" + strings.Repeat("A", 20),
			"glpat-" + strings.Repeat("A", 19),
		},
		"npm-token": {
			"npm_" + strings.Repeat("A", 20),
			"npm_" + strings.Repeat("A", 19),
		},
		"slack-token": {
			"xoxb-" + strings.Repeat("A", 10),
			"xoxs-" + strings.Repeat("A", 20),
		},
		"anthropic-or-openai-key": {
			"sk-ant-" + strings.Repeat("A", 8),
			"sk-demo-" + strings.Repeat("A", 20),
		},
		"stripe-key": {
			"sk_live_" + strings.Repeat("A", 16),
			"sk_test_" + strings.Repeat("A", 24),
		},
		"digitalocean-token": {
			"dop_v1_" + strings.Repeat("A", 20),
			"dop_v1_" + strings.Repeat("A", 19),
		},
		"google-api-key": {
			"AIza" + strings.Repeat("A", 35),
			"AIza" + strings.Repeat("A", 34),
		},
		"aws-secret-access-key": {
			"aws_secret_access_key=" + strings.Repeat("A", 40),
			"value=" + strings.Repeat("A", 40),
		},
		"jwt": {
			"eyJ" + strings.Repeat("A", 8) + "." + strings.Repeat("B", 8) + "." + strings.Repeat("C", 8),
			"eyJ-not-a-jwt",
		},
		"database-connection-string": {
			"postgres://user:pass@db.example.test/app",
			"https://user:pass@example.test/path",
		},
	}
	if len(examples) != len(secretRules) {
		t.Fatalf("examples cover %d rules, table has %d", len(examples), len(secretRules))
	}
	for _, rule := range secretRules {
		pair, ok := examples[rule.kind]
		if !ok {
			t.Fatalf("missing examples for %q", rule.kind)
		}
		if !ruleMatches(rule, pair[0]) {
			t.Errorf("%s does not match its positive example", rule.kind)
		}
		if ruleMatches(rule, pair[1]) {
			t.Errorf("%s matches its negative example %q", rule.kind, pair[1])
		}
	}
}

// prefixCountsFor 给出 canon 视图上各变体字面前缀的出现次数。
// 扫描器用它给「匹配尝试」计费，单规则判定路径也需要同样的输入。
func prefixCountsFor(canon string) []int32 {
	return secretPrefixMatcher.countMatches(canon)
}

// ruleMatches 报告单条规则是否在 body 上命中。
// 走的是扫描器自身的判定路径（needle 预筛 + 规范化窗口 + 左守卫 + verify），
// 不是单看某条正则——左守卫已从正则里挪到 Go 侧，只看正则会漏掉守卫的影响。
func ruleMatches(rule secretRule, body string) bool {
	canon, lower, shifts := normalizeWindow(nil, nil, []byte(body))
	if !hasNeedle(lower, rule.needles) {
		return false
	}
	_, ok, err := findRuleMatch(compileRule(rule), canon, body, shifts, prefixCountsFor(canon), nil)
	if err != nil {
		panic(err)
	}
	return ok
}

func TestSecretDetectionErrorNamesTypeAndOffsetWithoutSecretValue(t *testing.T) {
	// Save's wrapped sentinel must retain the API-facing errors.Is contract while
	// exposing only a rule name and tar offset for server-side diagnostics.
	path := testutil.MkTarBody(t, "fixture.txt", "STRIPE_KEY=sk_live_"+strings.Repeat("A", 24))
	match, err := findSecret(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if match == nil {
		t.Fatal("findSecret did not report a match")
	}
	if match.kind == "" || match.offset < 0 {
		t.Fatalf("match = %+v", match)
	}
	if strings.Contains(match.Error(), "sk_live_") || strings.Contains(match.Error(), strings.Repeat("A", 24)) {
		t.Fatalf("secret value leaked in error: %q", match.Error())
	}
}

func TestSaveReturnsTypedSecretDetectionError(t *testing.T) {
	s := openSource(t)
	f, err := os.Open(testutil.MkTarBody(t, "fixture.txt", "STRIPE_KEY=sk_live_"+strings.Repeat("A", 24)))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	_, err = s.Save(context.Background(), "demo", "actor", f, 1<<20)
	if !errors.Is(err, ErrSecretDetected) {
		t.Fatalf("Save error = %v, want ErrSecretDetected", err)
	}
	var match *secretMatch
	if !errors.As(err, &match) || match.kind != "stripe-key" || match.offset < 0 {
		t.Fatalf("Save error = %v, match = %+v", err, match)
	}
	if strings.Contains(err.Error(), "sk_live_") || strings.Contains(err.Error(), strings.Repeat("A", 24)) {
		t.Fatalf("secret value leaked in Save error: %q", err.Error())
	}
}
