package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/MisonL/pve-ci/internal/credential"
)

// 密钥扫描：规则表与匹配器。
//
// 匹配在「规范化窗口」上进行，规则因此可以写成大小写敏感的小写正则。
// 这一点决定了扫描成本：RE2 只在正则以字面量开头时启用前缀快扫（memchr 级跳过），
// 而 `(?i)` 与开头的 `(?:^|[^a-z0-9_])` 守卫都会让前缀失效，整条规则退化成逐字节
// 重扫整个窗口——16 条规则、1MiB 窗口实测 ~1.2s/MiB，256MiB 上传就是 300s 级 CPU。
//
// 因此：
//   - 规则写成小写，匹配对象是规范化窗口；
//   - 左边界守卫不写进正则（写进去同样毁掉前缀快扫），改由 Go 侧按字符判断；
//   - 右边界守卫留在正则里（它在模式尾部，不影响前缀优化）。
//
// 「规范化」的定义必须与旧实现的 `(?i)` 完全等价，否则规则会漏报或误报。
// Go 的 `(?i)` 是 Unicode 简单折叠：ASCII 字母里只有 's'（→ U+017F 长 s）与
// 'k'（→ U+212A 开尔文符号）存在表外等价字符。把窗口按同一套规则规范化
// （ASCII 小写 + 这两个字符折成 ASCII），于是「对原文用 (?i) 正则」严格等价于
// 「对规范化窗口用大小写敏感正则」——包括字符类：旧正则的 `(?i)[a-z0-9]` 在原文上
// 接受 {a-z,A-Z,0-9,ſ,K}，规范化后正好是 {a-z,0-9}。
//
// 三处口径必须逐条对齐（差分测试 secretScanDiffTest 与随机对拍盯着它们）：
//   - needle 预筛用「只做 ASCII 小写」的窗口：旧实现预筛时不做 Unicode 折叠，
//     这个区别是旧实现的行为本身，必须原样保留。
//   - 左守卫按旧实现的字符类语义判断（`\b` 是 ASCII 词边界；`[^…]` 是折叠闭包），
//     且在原文上判定。
//   - 报出的偏移指向旧实现整个匹配的起点：吃掉字符的左守卫会让偏移落在守卫字符上，
//     而 `^` 形态的守卫是零宽的，偏移落在凭据上。
type secretRule struct {
	kind string
	// needles 是命中该规则前必须出现的字面串（全小写，任一出现才跑规则）。
	// 与旧实现同口径：任何一次命中都蕴含其中至少一个 needle 出现，
	// 所以这条预筛只影响快慢，不影响检出结果。
	needles []string
	// left 是左边界守卫的旧正则形态，只用于生成旧语义的正则做差分测试；
	// 实际匹配由 leftClass 在 Go 侧判断。
	left string
	// leftConsumes 为真表示旧守卫会吃掉一个字符（`(?:^|[^…])` 形态）：
	// 旧实现报出的偏移指向守卫字符，而不是凭据本身。
	leftConsumes bool
	// right 是右边界守卫，直接拼在正则尾部。
	right string
	// variants 是该规则的字面前缀变体，每个变体 = 字面量前缀 + 其余正则片段。
	// 拆成变体是为了让每个正则都以字面量开头。
	variants []secretVariant
	// verify 对命中做二次判定（RE2 没有后顾，做不了「值必须像凭据」这种断言）。
	// submatch[0] 是整段命中，submatch[1] 通常是疑似凭据的值。
	verify func(submatch []string) bool
}

type secretVariant struct {
	prefix string
	body   string
}

// 左边界守卫的分类。守卫的语义是「前一个字符不能属于哪一类」。
//
// classBoundary 来自 `\b`：Go 的 \b 是 ASCII 词边界（[0-9A-Za-z_]）。
// 其余三类来自 `[^…]` 形态的字符类：被排除的是该字符类在 `(?i)` 下的
// Unicode 折叠闭包，即 ASCII 字母数字（下划线、连字符视规则而定）
// 外加 's' 的 U+017F 与 'k' 的 U+212A。
const (
	classNone = iota
	classBoundary
	classWord
	classAlnum
	classAlnumDash
)

func leftClass(left string) int {
	switch left {
	case "":
		return classNone
	case `\b`:
		return classBoundary
	case `(?:^|[^a-z0-9_])`:
		return classWord
	case `(?:^|[^a-z0-9])`:
		return classAlnum
	case `(?:^|[^a-z0-9_-])`:
		return classAlnumDash
	default:
		return classNone
	}
}

// secretRules 是源码快照扫描规则的唯一出处。规则只记录类型和匹配形态，
// 命中时不保留或回显匹配到的凭据内容。
var secretRules = []secretRule{
	{kind: "pem-private-key",
		needles: []string{"private key"},
		left:    "",
		right:   "",
		variants: []secretVariant{
			{prefix: "-----begin ", body: `(?:openssh |rsa |ec |dsa |encrypted )?private key-----`},
			{prefix: "-----begin pgp ", body: `private key block-----`},
		}},
	// 赋值型规则（token / bearer）要求「值像凭据」：散文（"bearer tokens for
	// authentication"）与普通代码（"access_token = get_token()"）此前被判成泄密，
	// 合法源码整包被 400 拒掉。值的判定交给 verify（RE2 无后顾，断言写在代码里）。
	{kind: "pve-token-assignment",
		needles: []string{"pveapitoken", "pve_ci_token"},
		left:    `\b`,
		right:   "",
		variants: []secretVariant{
			{prefix: "pveapitoken", body: `\s*[:=]\s*["']?([^\s"',;]{8,})`},
			{prefix: "pve_ci_token", body: `\s*[:=]\s*["']?([^\s"',;]{8,})`},
		},
		verify: verifyCredentialValue},
	{kind: "token-assignment",
		needles: []string{"github_token", "access_token"},
		left:    `\b`,
		right:   "",
		variants: []secretVariant{
			{prefix: "github_token", body: `\s*[:=]\s*["']?([^\s"',;]{8,})`},
			{prefix: "access_token", body: `\s*[:=]\s*["']?([^\s"',;]{8,})`},
		},
		verify: verifyCredentialValue},
	{kind: "bearer-token",
		// 不在 bearer 前要求词边界：日志/源码里常见 "...xxxbearer <token>" 这类形态，
		// 词边界会把真凭据放过。是否算凭据交给 verify（值长度 + 形态）。
		//
		// 旧实现把可选的 "authorization:" 前缀写进了正则，那会让「authorization:」
		// 成为字面前缀失效、也改变报出的偏移。这里拆成两个变体：命中位置与旧实现
		// 一致（授权头在前时偏移指向 "authorization"），各自仍以字面量开头。
		needles: []string{"bearer"},
		left:    "",
		right:   "",
		variants: []secretVariant{
			{prefix: "authorization", body: `\s*:\s*bearer\s+([^\s"',;]{6,})`},
			{prefix: "bearer", body: `\s+([^\s"',;]{6,})`},
		},
		verify: verifyCredentialValue},
	{kind: "aws-access-key-id",
		needles:      []string{"akia", "asia"},
		left:         `(?:^|[^a-z0-9])`,
		leftConsumes: true,
		right:        `(?:$|[^a-z0-9])`,
		variants: []secretVariant{
			{prefix: "akia", body: `[a-z0-9]{16}`},
			{prefix: "asia", body: `[a-z0-9]{16}`},
		}},
	{kind: "github-token",
		needles:      []string{"ghp_", "github_pat_"},
		left:         `(?:^|[^a-z0-9_])`,
		leftConsumes: true,
		right:        `(?:$|[^a-z0-9_])`,
		variants: []secretVariant{
			{prefix: "ghp_", body: `[a-z0-9]{20,}`},
			{prefix: "github_pat_", body: `[a-z0-9_]{20,}`},
		}},
	{kind: "gitlab-token",
		needles:      []string{"glpat-"},
		left:         `(?:^|[^a-z0-9_])`,
		leftConsumes: true,
		right:        `(?:$|[^a-z0-9_-])`,
		variants: []secretVariant{
			{prefix: "glpat-", body: `[a-z0-9_-]{20,}`},
		}},
	{kind: "npm-token",
		needles:      []string{"npm_"},
		left:         `(?:^|[^a-z0-9_])`,
		leftConsumes: true,
		right:        `(?:$|[^a-z0-9])`,
		variants: []secretVariant{
			{prefix: "npm_", body: `[a-z0-9]{20,}`},
		}},
	{kind: "slack-token",
		needles:      []string{"xox"},
		left:         `(?:^|[^a-z0-9_])`,
		leftConsumes: true,
		right:        `(?:$|[^a-z0-9-])`,
		variants: []secretVariant{
			{prefix: "xox", body: `[abpr]-[a-z0-9-]{10,}`},
		}},
	{kind: "anthropic-or-openai-key",
		needles:      []string{"sk-ant-", "sk-proj-"},
		left:         `(?:^|[^a-z0-9_])`,
		leftConsumes: true,
		right:        `(?:$|[^a-z0-9_-])`,
		variants: []secretVariant{
			{prefix: "sk-ant-", body: `[a-z0-9_-]{8,}`},
			{prefix: "sk-proj-", body: `[a-z0-9_-]{8,}`},
		}},
	{kind: "stripe-key",
		needles:      []string{"sk_live_", "rk_live_"},
		left:         `(?:^|[^a-z0-9_])`,
		leftConsumes: true,
		right:        `(?:$|[^a-z0-9])`,
		variants: []secretVariant{
			{prefix: "sk_live_", body: `[a-z0-9]{16,}`},
			{prefix: "rk_live_", body: `[a-z0-9]{16,}`},
		}},
	{kind: "digitalocean-token",
		needles:      []string{"dop_v1_"},
		left:         `(?:^|[^a-z0-9_])`,
		leftConsumes: true,
		right:        `(?:$|[^a-z0-9])`,
		variants: []secretVariant{
			{prefix: "dop_v1_", body: `[a-z0-9]{20,}`},
		}},
	{kind: "google-api-key",
		needles:      []string{"aiza"},
		left:         `(?:^|[^a-z0-9_-])`,
		leftConsumes: true,
		right:        `(?:$|[^a-z0-9_-])`,
		variants: []secretVariant{
			{prefix: "aiza", body: `[a-z0-9_-]{35}`},
		}},
	{kind: "aws-secret-access-key",
		needles: []string{"aws_secret", "aws-secret", "awssecret", "secret_access", "secret-access", "secretaccess"},
		left:    `\b`,
		right:   `(?:$|[^a-z0-9+/=])`,
		variants: []secretVariant{
			{prefix: "aws", body: `[_-]?secret(?:[_-]?access)?[_-]?key\s*[:=]\s*["']?[a-z0-9+/]{40}(?:={0,2})?`},
			{prefix: "secret", body: `[_-]?access[_-]?key\s*[:=]\s*["']?[a-z0-9+/]{40}(?:={0,2})?`},
		}},
	{kind: "jwt",
		needles:      []string{"eyj"},
		left:         `(?:^|[^a-z0-9_])`,
		leftConsumes: true,
		right:        `(?:$|[^a-z0-9_-])`,
		variants: []secretVariant{
			{prefix: "eyj", body: `[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+`},
		}},
	{kind: "database-connection-string",
		needles: []string{"postgres://", "postgresql://", "mysql://", "mariadb://", "mongodb://", "mongodb+srv://",
			"redis://", "rediss://", "amqp://", "amqps://", "mssql://", "sqlserver://", "cassandra://",
			"memcached://", "nats://", "kafka://"},
		left:  `\b`,
		right: "",
		variants: []secretVariant{
			{prefix: "postgres://", body: `(?:[^\/\s:@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "postgresql://", body: `(?:[^\/\s:@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "mysql://", body: `(?:[^\/\s:@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "mariadb://", body: `(?:[^\/\s:@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "mongodb://", body: `(?:[^\/\s:@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "mongodb+srv://", body: `(?:[^\/\s@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "redis://", body: `(?:[^\/\s@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "rediss://", body: `(?:[^\/\s@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "amqp://", body: `(?:[^\/\s@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "amqps://", body: `(?:[^\/\s@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "mssql://", body: `(?:[^\/\s@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "sqlserver://", body: `(?:[^\/\s@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "cassandra://", body: `(?:[^\/\s@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "memcached://", body: `(?:[^\/\s@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "nats://", body: `(?:[^\/\s@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
			{prefix: "kafka://", body: `(?:[^\/\s@]+:[^\/\s@]*|:[^\/\s@]*)@[^\/\s?#]+`},
		}},
}

// compiledRule 是 secretRule 的编译结果。
type compiledRule struct {
	kind         string
	needles      []string
	leftClass    int
	leftConsumes bool
	verify       func(submatch []string) bool
	// res 是各变体的编译正则（已拼上右守卫）。
	res []*regexp.Regexp
	// resNsPerByte 与 res 一一对应：每个变体每扫描一个字节的估算 CPU 成本（纳秒）。
	// 有字面前缀的变体走 RE2 的前缀快扫（memchr 级），没有的走 NFA 逐字节重扫，
	// 实测两者差约 134 倍。预算按估算成本计费，规则一旦丢掉字面前缀，
	// 预算立刻超限——否则纯字节计数看不出这种回归（扫的字节数一样，CPU 差两个数量级）。
	resNsPerByte []float64
	// needleIDs 是本规则 needle 在 needle 模式表里的下标。
	// 规则是否触发按「needle 是否出现」判定，口径必须与旧实现逐条 Contains 一致：
	// 旧实现在 ASCII 小写视图上判断，Unicode 折叠视图上判断会多触发规则
	// （例：源文本里 'K' 是 U+212A 时，旧实现认为 "akia" 没出现，规则不跑）。
	needleIDs []int32
	// variantPrefixIDs 与 res 一一对应：变体字面前缀在 prefix 模式表里的下标。
	// 它的出现次数即该变体正则的「尝试」次数（有字面前缀的正则会从前缀的
	// 每次出现处尝试匹配一次），是密集 needle 语料的主要成本。
	variantPrefixIDs []int32
}

// secretPatternTable 是预筛用的全部字面串（规则 needle 与变体字面前缀）的去重表。
type secretPatternTable struct {
	patterns []string
	index    map[string]int32
}

// id 返回字面串在模式表里的下标；不在表里则追加。
func (t *secretPatternTable) id(s string) int32 {
	if i, ok := t.index[s]; ok {
		return i
	}
	i := int32(len(t.patterns))
	t.patterns = append(t.patterns, s)
	t.index[s] = i
	return i
}

// secretNeedleTable 是规则 needle 的模式表。needle 决定「这条规则要不要跑」，
// 判定必须在 ASCII 小写视图（lower）上做，口径与旧实现逐条 strings.Contains 一致：
// 旧实现预筛时不做 Unicode 折叠，在折叠视图上判断会多触发规则
// （例：源文本的 'K' 是 U+212A 时，旧实现认为 "akia" 没出现，规则不跑）。
var secretNeedleTable = buildSecretNeedleTable()

func buildSecretNeedleTable() *secretPatternTable {
	t := &secretPatternTable{index: map[string]int32{}}
	for _, r := range secretRules {
		for _, nd := range r.needles {
			t.id(nd)
		}
	}
	return t
}

// secretPrefixTable 是变体字面前缀的模式表。前缀出现次数即该变体正则的
// 「匹配尝试」次数：有字面前缀的正则会从前缀的每次出现处尝试匹配一次。
// 计数必须在正则实际搜索的视图（canon，含 Unicode 折叠）上做。
var secretPrefixTable = buildSecretPrefixTable()

func buildSecretPrefixTable() *secretPatternTable {
	t := &secretPatternTable{index: map[string]int32{}}
	for _, r := range secretRules {
		for _, v := range r.variants {
			t.id(v.prefix)
		}
	}
	return t
}

// secretNeedleMatcher 跑在 lower 视图上：判定哪些规则可能有命中。
// 一遍扫完窗口，替代逐条 strings.Contains（那是 43 遍窗口扫描）。
var secretNeedleMatcher = buildNeedleMatcher(secretNeedleTable.patterns)

// secretPrefixMatcher 跑在 canon 视图上：数出每个变体前缀的出现次数，
// 用来估算该变体正则要做多少次匹配尝试。
var secretPrefixMatcher = buildNeedleMatcher(secretPrefixTable.patterns)

func compileSecretRules() []compiledRule {
	out := make([]compiledRule, 0, len(secretRules))
	for _, r := range secretRules {
		out = append(out, compileRule(r))
	}
	return out
}

var compiledSecretRules = compileSecretRules()

// compileRule 编译单条规则。
func compileRule(r secretRule) compiledRule {
	c := compiledRule{
		kind:         r.kind,
		needles:      r.needles,
		leftClass:    leftClass(r.left),
		leftConsumes: r.leftConsumes,
		verify:       r.verify,
	}
	for _, nd := range r.needles {
		c.needleIDs = append(c.needleIDs, secretNeedleTable.id(nd))
	}
	for _, v := range r.variants {
		// 前缀是字面文本：编译成正则前要转义（"mongodb+srv://" 的 '+' 否则是量词）。
		re := regexp.MustCompile(regexp.QuoteMeta(v.prefix) + v.body + r.right)
		c.res = append(c.res, re)
		// 变体必须以字面量开头，否则 RE2 退化成逐字节重扫整个窗口。
		// 这里直接判实际编译出来的正则，不靠调用方自觉。
		rate := variantScanNsPerByte
		if p, _ := re.LiteralPrefix(); p == "" {
			rate = variantScanNsPerByteSlow
		}
		c.resNsPerByte = append(c.resNsPerByte, rate)
		c.variantPrefixIDs = append(c.variantPrefixIDs, secretPrefixTable.id(v.prefix))
	}
	return c
}

// ruleMayMatch 报告该规则在当前窗口里是否可能有命中。
// 口径与旧实现逐条 strings.Contains 一致：任一 needle 出现即认为该规则可能命中。
func ruleMayMatch(rule compiledRule, counts []int32) bool {
	for _, id := range rule.needleIDs {
		if counts[id] > 0 {
			return true
		}
	}
	return false
}

// ErrScanBudgetExceeded 表示这次快照的密钥扫描超出了允许的工作量上限。
// 快照不会被接受（失败关闭）：扫描没跑完就不能说它干净。
var ErrScanBudgetExceeded = errors.New("source: secret scan budget exceeded")

// 扫描成本模型。
//
// 预算的单位是「估算 CPU 纳秒」：每一项都对应一次实测过的操作，
// 阈值取实测值的上限留余量，才有意义、可复现。
// 实测环境：Intel i7-10700 / darwin-arm64。
//
// 三项成本：
//
// 1. windowScanNsPerByte：扫一遍窗口的固定成本（规范化 + 两遍自动机）。
// 2. resNsPerByte：变体正则逐字节扫描的成本，分「有字面前缀」和「没有」两档。
// 3. attemptNs：一次「匹配尝试」的成本；匹配尝试被守卫或 verify 否决时再加 rejectSurchargeNs。
//
// 关键点：第 3 项与字节数无关，只与**候选个数**有关。有字面前缀的正则从前缀
// 的每次出现处尝试一次，所以「前缀出现次数」就是尝试次数的上界。
// 密集 needle 语料的成本大头在这里，也是把 CPU 拖到分钟级的形态。
const (
	// windowScanNsPerByte 是扫一遍窗口的固定成本。
	// 实测：规范化 7.24 ns/字节 + needle 自动机 2.26 ns/字节 + 前缀自动机 2.81 ns/字节 ≈ 12.3。
	windowScanNsPerByte = 13

	// resNsPerByte 是变体正则逐字节扫描的成本，分两档。
	//
	// 实测（无命中，正则扫全窗口）：
	//
	//	有字面前缀（"ghp_[a-z0-9]{20,}…"）：0.44 ns/字节
	//	无字面前缀（(?i) + 左守卫）    ：58.92 ns/字节
	//
	// 差约 134 倍。RE2 只在正则以字面量开头时才启用前缀快扫
	// （$GOROOT/src/regexp/exec.go 的 machine.match 里走 i.index 快跳），
	// `(?i)` 与开头的 `(?:^|[^…])` 守卫都会让前缀失效，整条规则退化成逐字节重扫。
	// 预算按这两档分别计费：规则一旦丢掉字面前缀，预算立刻超限——
	// 否则纯字节计数看不出这种回归（扫过的字节数一样，CPU 差两个数量级）。
	//
	// 有字面前缀的档位取 0.5 而不是 0：前缀出现处的尝试另由 attemptNs 计费，
	// 这里只计快扫本身。
	variantScanNsPerByte     = 0.5
	variantScanNsPerByteSlow = 60

	// attemptNs 是一次「候选出现、正则在候选上试匹配一次」的成本。
	//
	// 实测（含字面前缀的 github-token 正则，候选尾部不满足约束）：约 400–600 ns。
	attemptNs = 600

	// rejectSurchargeNs 是匹配尝试被否决时的附加成本：
	// 候选的正文对上了，但左守卫或 verify 否掉了，引擎要重新搜索。
	//
	// 实测（守卫否决，2.1µs 总成本 - attemptNs 600ns ≈ 1500ns）：
	// 5000 / 20000 / 80000 次否决分别 2.27 / 1.78 / 2.24 µs/次，与候选密度无关。
	rejectSurchargeNs = 1500
)

// budgetNsPerUploadByte 是每上传字节允许的最大估算 CPU 成本（纳秒）。
//
// 构成（各项都是实测口径，见上）：
//
//	扫一遍窗口：windowScanNsPerByte = 13
//	规则触发时逐字节扫窗口：规则数 × resNsPerByte（有前缀的规则 0.5）
//	匹配尝试：尝试次数 × attemptNs（被否决的再加 rejectSurchargeNs）
//
// 阈值取 300 ns/字节，即每字节最多允许 300ns 估算 CPU（下面是模型估算值，
// 实测值见扫描成本模型开头的注释；估算总体比实测保守）：
//
//	干净语料（无 needle）：13.5 ns/字节                —— 通过（22 倍余量）
//	pve-ci 仓库源码：35.1 ns/字节                      —— 通过（8.5 倍余量）
//	真实文档（9 种格式各出现一次）：87.5 ns/字节        —— 通过（3.4 倍余量）
//	对抗语料（4 字节一个前缀）：164 ns/字节             —— 通过（1.8 倍余量）
//
// 预算是**上限**而不是过滤器：对抗语料也「通过」是预期行为——它只是稠密，
// 不构成 DoS。上限给「扫描器改坏了」设天花板：任何形态都不会让一次上传
// 烧掉无界的 CPU。旧实现没有上限：命中 needle 的窗口全量跑 16 条 (?i) 正则，
// 1MiB≈1.2s，256MiB≈312s CPU。规则一旦丢掉字面前缀（16 条变体 × 60 ns/字节），
// 估算值立刻超过 300 ns/字节——上限会当场拒绝，而不是等实测才发现退化。
const budgetNsPerUploadByte = 300

// budgetAbsoluteCapNs 是单次上传的绝对上限（纳秒）：10s 估算 CPU。
// 不设绝对上限的话，256MiB（Server 的 maxBytes 上限）乘以 300ns/字节 = 77s。
// 绝对上限把最坏情况钉在 10s，超限同样失败关闭。
const budgetAbsoluteCapNs = 10_000_000_000

// budgetAbsoluteFloorNs 是与上传大小无关的绝对下限（纳秒）。
//
// 小快照即使内容稠密也只有几毫秒 CPU（实测 110KB 的稠密文档约 9ms），
// 不该因为「单位用量高」被拒。下限取 100ms 的估算 CPU。
const budgetAbsoluteFloorNs = 100_000_000

// scanBudget 给扫描工作量的上限，单位是估算 CPU 纳秒。
// 上限按上传字节数折算：扫描器对每个变体最多把整个窗口扫一遍
// （窗口重叠会重复扫一部分），因此总工作量与上传大小成正比。
type scanBudget struct {
	maxNs  int64
	usedNs int64
}

func newScanBudget(uploadBytes int64) *scanBudget {
	max := uploadBytes * budgetNsPerUploadByte
	if uploadBytes > budgetAbsoluteCapNs/budgetNsPerUploadByte || max > budgetAbsoluteCapNs {
		max = budgetAbsoluteCapNs
	}
	if max < budgetAbsoluteFloorNs {
		max = budgetAbsoluteFloorNs
	}
	return &scanBudget{maxNs: max}
}

func (b *scanBudget) charge(ns int64) error {
	b.usedNs += ns
	if b.usedNs > b.maxNs {
		return fmt.Errorf("%w: %d ns > %d ns", ErrScanBudgetExceeded, b.usedNs, b.maxNs)
	}
	return nil
}

// secretMatch 是一次密钥命中。只记类型与偏移，不保留凭据内容。
type secretMatch struct {
	kind   string
	offset int64
}

func (m *secretMatch) Error() string {
	return fmt.Sprintf("%s: %s at offset %d", ErrSecretDetected, m.kind, m.offset)
}

func (m *secretMatch) Unwrap() error { return ErrSecretDetected }

// findSecret 按块扫描整个 tar 流。二进制快照可能整份没有换行，
// 不能按行切分；块之间保留固定重叠，避免规则跨块漏检。
func findSecret(ctx context.Context, path string) (*secretMatch, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return findSecretBudgeted(ctx, f, newScanBudget(info.Size()))
}

// findSecretBudgeted 在给定预算下扫描。budget 为 nil 表示不限制（仅测试用）。
func findSecretBudgeted(ctx context.Context, r io.Reader, budget *scanBudget) (*secretMatch, error) {
	const chunk = 1 << 20
	const overlap = 1 << 16
	buf := make([]byte, chunk)
	win := make([]byte, 0, chunk+overlap)
	canonBuf := make([]byte, 0, chunk+overlap)
	lowerBuf := make([]byte, 0, chunk+overlap)
	var windowOffset int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, rerr := r.Read(buf)
		if n > 0 {
			win = append(win, buf[:n]...)
			canon, lower, shifts := normalizeWindow(canonBuf, lowerBuf, win)
			hay := string(win)
			// needle 预筛：旧实现对每条规则逐个 strings.Contains（全部规则
			// 43 条 needle = 43 遍窗口扫描）。这里换成一遍 Aho-Corasick 自动机，
			// 判定口径与逐条 Contains 完全一致（needle 出现与否，不看位置）。
			// 预筛本身要扫窗口，这部分工作量计入预算：不计的话
			// 「没有 needle 的大文件」完全不耗预算，预算形同虚设。
			//
			// needleCounts 跑在 lower 视图（与旧实现同口径），决定哪些规则要跑；
			// prefixCounts 跑在 canon 视图（正则实际搜索的视图），给出每个变体
			// 前缀的出现次数，即该变体的匹配尝试次数——密集 needle 语料的成本大头。
			needleCounts := secretNeedleMatcher.countMatches(lower)
			prefixCounts := secretPrefixMatcher.countMatches(canon)
			if budget != nil {
				// 扫一遍窗口的固定成本：规范化（两份视图）+ 一遍自动机。
				if err := budget.charge(int64(len(win)) * windowScanNsPerByte); err != nil {
					return nil, err
				}
			}
			for _, rule := range compiledSecretRules {
				if !ruleMayMatch(rule, needleCounts) {
					continue
				}
				start, ok, err := findRuleMatch(rule, canon, hay, shifts, prefixCounts, budget)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
				return &secretMatch{kind: rule.kind, offset: windowOffset + int64(start)}, nil
			}
			if len(win) > overlap {
				drop := len(win) - overlap
				windowOffset += int64(drop)
				win = win[drop:]
			}
		}
		if errors.Is(rerr, io.EOF) {
			return nil, nil
		}
		if rerr != nil {
			return nil, rerr
		}
	}
}

// scanNs 把「扫过的字节数 × 每字节速率」换算成估算纳秒（四舍五入）。
func scanNs(n int, nsPerByte float64) int64 {
	if n <= 0 {
		return 0
	}
	return int64(float64(n)*nsPerByte + 0.5)
}

// findRuleMatch 返回该规则在窗口内最靠左的、满足左守卫且通过 verify 的命中，
// 偏移是相对原始 tar 的字节偏移（与旧实现一致）。
//
// 旧实现是一条含交替（alternation）的正则：按起点从左到右取第一个匹配，
// 且匹配区间不重叠。这里把各变体合并成同样的推进方式：
//   - floor 记录下一个候选的最小起点，对应旧实现的「非重叠推进」；
//   - 起点相同时按变体顺序取先者，对应旧实现交替的优先级；
//   - 守卫吃掉字符的规则在 verify 不通过后要多推进一个字节：
//     旧实现的匹配区间含守卫字符，下一次匹配的起点必须落在该区间之外。
//
// 候选按变体缓存：每个变体只在自己被消耗时才重新搜索。
// 不缓存的话，一个在窗口里已经没有命中的变体会在每一轮拒绝后重扫整个窗口，
// 候选一多就是平方级。
//
// prefixCounts 给出各变体字面前缀在本窗口的出现次数，用来给「匹配尝试」计费：
// 有字面前缀的正则会从前缀的每次出现处尝试匹配一次，密集 needle 语料的成本大头。
func findRuleMatch(rule compiledRule, canon, hay string, shifts []foldShift, prefixCounts []int32, budget *scanBudget) (int, bool, error) {
	type variantCand struct {
		have  bool
		start int   // 候选起点（canon 坐标）
		loc   []int // 候选的子匹配下标（canon 坐标，相对 canon[0:]）
	}
	cands := make([]variantCand, len(rule.res))
	cursors := make([]int, len(rule.res))
	done := make([]bool, len(rule.res))
	attempted := make([]bool, len(rule.res))
	floor := 0
	for {
		// 给每个还没有候选的变体找一个候选。
		for vi, re := range rule.res {
			if cands[vi].have || done[vi] {
				continue
			}
			pos := cursors[vi]
			if pos > len(canon) {
				done[vi] = true
				continue
			}
			if !attempted[vi] {
				// 这个变体即将第一次搜索：它要做的匹配尝试次数约等于前缀出现次数
				// （RE2 逐个前缀出现处尝试）。按整窗口的前缀计数一次计费——
				// 该变体后续的多次重搜总共也不会超过这个数。
				attempted[vi] = true
				if budget != nil {
					attempts := int64(prefixCounts[rule.variantPrefixIDs[vi]])
					if err := budget.charge(attempts * attemptNs); err != nil {
						return 0, false, err
					}
				}
			}
			loc := re.FindStringSubmatchIndex(canon[pos:])
			if loc == nil {
				// 这个变体在窗口里没有命中了：记下来，别再重扫。
				if budget != nil {
					if err := budget.charge(scanNs(len(canon)-pos, rule.resNsPerByte[vi])); err != nil {
						return 0, false, err
					}
				}
				done[vi] = true
				continue
			}
			start := pos + loc[0]
			if budget != nil {
				// 引擎扫过的区间：从上次位置到本次命中起点。
				if err := budget.charge(scanNs(start-pos, rule.resNsPerByte[vi])); err != nil {
					return 0, false, err
				}
			}
			cands[vi] = variantCand{have: true, start: start, loc: loc}
		}
		// 取最靠左的候选；起点相同按变体顺序取先者（对应旧实现的交替优先级）。
		bestVi := -1
		for vi := range cands {
			if !cands[vi].have {
				continue
			}
			if bestVi == -1 || cands[vi].start < cands[bestVi].start {
				bestVi = vi
			}
		}
		if bestVi == -1 {
			return 0, false, nil
		}
		if cands[bestVi].start < floor {
			// 落在上一处匹配的区间里，旧实现不会看它：丢掉这个候选，从 floor 重找。
			cands[bestVi].have = false
			if cursors[bestVi] < floor {
				cursors[bestVi] = floor
			}
			continue
		}
		// 规范化窗口的下标换回原始字节下标：守卫与 verify 都按原文判定。
		rawStart := rawOffset(shifts, cands[bestVi].start)
		if !leftGuardOK(hay, rawStart, rule.leftClass) {
			// 守卫不成立：旧实现的 RE2 从下一个起点继续。
			// 同一规则各变体共用同一套守卫语义，所以 floor 一并推进。
			if budget != nil {
				if err := budget.charge(rejectSurchargeNs); err != nil {
					return 0, false, err
				}
			}
			cands[bestVi].have = false
			cursors[bestVi] = cands[bestVi].start + 1
			floor = cands[bestVi].start + 1
			continue
		}
		if rule.verify == nil || rule.verify(submatchOf(hay, rawLoc(shifts, cands[bestVi].loc))) {
			// 旧实现报的是整个匹配的起点：守卫吃掉一个字符的规则，
			// 起点落在守卫字符上（比凭据本身早一个字符）。
			// 守卫字符可能是多字节的（如 'é'），要按字符退，不是按字节退。
			offset := rawStart
			if rule.leftConsumes && offset > 0 {
				_, size := utf8.DecodeLastRuneInString(hay[:offset])
				offset -= size
			}
			return offset, true, nil
		}
		// verify 不通过：旧实现的 FindAll 从命中末尾继续（命中区间不重叠）。
		if budget != nil {
			if err := budget.charge(rejectSurchargeNs); err != nil {
				return 0, false, err
			}
		}
		end := cands[bestVi].start + (cands[bestVi].loc[1] - cands[bestVi].loc[0])
		cands[bestVi].have = false
		cursors[bestVi] = end
		floor = end
		if rule.leftConsumes {
			// 旧实现的匹配区间还含守卫字符，下一处候选要落在它之外。
			floor++
		}
	}
}

// foldShift 记录一次「规范化导致的字节位移」：规范化视图里的字符比原文少若干字节。
type foldShift struct {
	// from 是该字符在规范化视图里的字节下标。
	from int
	// extra 是它在原文里比规范化后多出的字节数。
	extra int
}

// normalizeWindow 生成两个视图：
//   - canon：ASCII 小写 + Unicode 折叠（U+017F→s、U+212A→k），用于正则匹配；
//   - lower：只做 ASCII 小写，用于 needle 预筛（旧实现的预筛口径）。
//
// shifts 记录规范化视图到原文的下标映射，供守卫判定与 verify 取值使用。
func normalizeWindow(canonBuf, lowerBuf, src []byte) (canon, lower string, shifts []foldShift) {
	canonBuf = canonBuf[:0]
	lowerBuf = lowerBuf[:0]
	shifts = shifts[:0]
	for i := 0; i < len(src); {
		c := src[i]
		if c < utf8.RuneSelf {
			lowerBuf = append(lowerBuf, asciiLowerByte(c))
			canonBuf = append(canonBuf, asciiLowerByte(c))
			i++
			continue
		}
		r, size := utf8.DecodeRune(src[i:])
		switch r {
		case 'ſ', 'K':
			// Unicode 简单折叠把这两个字符折成 ASCII 's' / 'k'。
			canonBuf = append(canonBuf, byte(r))
			lowerBuf = append(lowerBuf, src[i:i+size]...)
			shifts = append(shifts, foldShift{from: len(canonBuf) - 1, extra: size - 1})
			i += size
		default:
			canonBuf = append(canonBuf, src[i:i+size]...)
			lowerBuf = append(lowerBuf, src[i:i+size]...)
			i += size
		}
	}
	return string(canonBuf), string(lowerBuf), shifts
}

// rawOffset 把规范化视图的下标换算成原文下标。
func rawOffset(shifts []foldShift, canonPos int) int {
	if len(shifts) == 0 {
		return canonPos
	}
	// shifts 按 from 递增；规范化视图里每个被折叠的字符都比原文少若干字节。
	delta := 0
	for _, s := range shifts {
		if s.from >= canonPos {
			break
		}
		delta += s.extra
	}
	return canonPos + delta
}

// rawLoc 把一组规范化视图下标换算成原文下标。
func rawLoc(shifts []foldShift, loc []int) []int {
	out := make([]int, len(loc))
	for i, v := range loc {
		if v < 0 {
			out[i] = v
			continue
		}
		out[i] = rawOffset(shifts, v)
	}
	return out
}

// leftGuardOK 判断匹配左侧的边界是否合法。
// 旧实现把守卫写进正则（如 (?i)(?:^|[^a-z0-9_])ghp_…），这里改成在 Go 侧判断：
// 守卫留在正则开头会毁掉 RE2 的字面前缀快扫。
func leftGuardOK(hay string, pos int, class int) bool {
	switch class {
	case classNone:
		return true
	case classBoundary:
		// Go 的 \b 是 ASCII 词边界：前一个字符不是 [0-9A-Za-z_] 即成立。
		return pos == 0 || !isWordByte(hay[pos-1])
	case classWord, classAlnum, classAlnumDash:
		// 旧守卫写作 `[^a-z0-9_]` 等字符类并带 (?i)：被排除的是该字符类的
		// Unicode 折叠闭包，所以判定要按字符（不是字节）做。
		if pos == 0 {
			return true
		}
		r, _ := utf8.DecodeLastRuneInString(hay[:pos])
		return !isFoldedWordRune(r, class)
	}
	return true
}

func isWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

// isFoldedWordRune 判断字符是否属于旧守卫字符类的折叠闭包。
func isFoldedWordRune(r rune, class int) bool {
	switch r {
	case 0x017F, 0x212A:
		// 's' 的长 s 与 'k' 的开尔文符号：Go 的 (?i) 把它们算作 s/k。
		return true
	}
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '_':
		return class == classWord || class == classAlnumDash
	case r == '-':
		return class == classAlnumDash
	}
	return false
}

// hasNeedle 是 needle 预筛：窗口里没有该规则的任一 needle 就不跑这条规则。
func hasNeedle(hayLower string, needles []string) bool {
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

// verifyCredentialValue 判定命中的「值」是否像真凭据：长度够、含大写或数字、
// 且不是明显占位符。散文与普通标识符不算。
func verifyCredentialValue(submatch []string) bool {
	if len(submatch) < 2 {
		return false
	}
	return credential.LooksLikeCredential(submatch[1])
}

// submatchOf 把 FindAllStringSubmatchIndex 的位置对还原成子串列表。
func submatchOf(hay string, loc []int) []string {
	out := make([]string, len(loc)/2)
	for i := range out {
		if loc[2*i] >= 0 {
			out[i] = hay[loc[2*i]:loc[2*i+1]]
		}
	}
	return out
}

// PrefixSamples 是扫描器认的 token 前缀与最小样本长度。
// 脱敏词表（internal/credential）必须覆盖它们：扫描器拦下的凭据，读回侧不能放过。
var PrefixSamples = []struct {
	Prefix string
	Tail   int
}{
	{"ghp_", 20}, {"github_pat_", 20}, {"glpat-", 20}, {"npm_", 20},
	{"xoxa-", 10}, {"xoxb-", 10}, {"xoxp-", 10}, {"xoxr-", 10},
	{"sk-ant-", 8}, {"sk-proj-", 8}, {"sk_live_", 16}, {"rk_live_", 16},
	{"dop_v1_", 20}, {"AIza", 35},
}

// asciiLowerByte 只折叠 ASCII A-Z。
func asciiLowerByte(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// asciiLower 把 src 按 ASCII 小写写入 dst 并返回用到的切片（dst 长度须 >= len(src)）。
func asciiLower(dst, src []byte) string {
	dst = dst[:len(src)]
	for i, c := range src {
		dst[i] = asciiLowerByte(c)
	}
	return string(dst)
}

// scanSecrets 报告文件里是否存在疑似凭据。
func scanSecrets(ctx context.Context, path string) (bool, error) {
	match, err := findSecret(ctx, path)
	if err != nil {
		return false, err
	}
	return match != nil, nil
}
