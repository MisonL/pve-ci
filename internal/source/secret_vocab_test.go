package source

import (
	"context"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/credential"
	"github.com/MisonL/pve-ci/internal/testutil"
)

// 上传扫描器不得把散文与普通代码当凭据：此前
// "This API uses bearer tokens for authentication."、"access_token = get_token()"、
// "PVEAPIToken = PVEAPIToken" 都被判成泄密，合法源码整包被 400 拒掉——
// 核心流程（上传源码快照）不可用。
func TestSecretScanIgnoresProseAndOrdinaryCode(t *testing.T) {
	cases := []string{
		"// This API uses bearer tokens for authentication.\n",
		"access_token = get_token()\n",
		"github_token = os.environ['GITHUB_TOKEN']\n",
		"PVEAPIToken = PVEAPIToken\n",
		"PVE_CI_TOKEN = PVE_CI_TOKEN\n",
		"Authorization: Bearer <your-token-here>\n",
		"# bearer tokens are issued by the identity provider\n",
	}
	for _, body := range cases {
		t.Run(body, func(t *testing.T) {
			f := testutil.MkTarBody(t, "s", body)
			got, err := findSecret(context.Background(), f)
			if err != nil {
				t.Fatal(err)
			}
			if got != nil {
				t.Fatalf("%q must not be flagged, got kind %s", body, got.kind)
			}
		})
	}
}

// 收紧不能放走真凭据：赋值型规则仍要拦下真值。
func TestSecretScanStillCatchesRealCredentialValues(t *testing.T) {
	value := fakeCredential() + "Mn9"
	cases := map[string]string{
		"bearer-token":         "Authorization: Bearer " + value + "\n",
		"token-assignment":     `access_token = "` + value + `"` + "\n",
		"pve-token-assignment": `PVEAPIToken = "` + value + `"` + "\n",
	}
	for kind, body := range cases {
		t.Run(kind, func(t *testing.T) {
			f := testutil.MkTarBody(t, "s", body)
			got, err := findSecret(context.Background(), f)
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || got.kind != kind {
				t.Fatalf("body=%q got %+v, want kind %s", body, got, kind)
			}
		})
	}
}

// 脱敏词表必须覆盖扫描器认的每一种 token 前缀：扫描器拦下的凭据，
// 读回侧不能放过（否则凭据原样进归档与 API 出口）。
func TestRedactionVocabularyCoversEveryScannerPrefix(t *testing.T) {
	for _, ps := range PrefixSamples {
		t.Run(ps.Prefix, func(t *testing.T) {
			token := ps.Prefix + strings.Repeat("A", ps.Tail)
			if !tokenPrefixMatches(token) {
				t.Fatalf("prefix %q is not covered by the shared redaction vocabulary", ps.Prefix)
			}
		})
	}
}

// tokenPrefixMatches 用共享词表判断一个 token 是否命中（词表是正则片段，单独编译）。
func tokenPrefixMatches(token string) bool {
	return credential.TokenPrefixRe.MatchString(token)
}
