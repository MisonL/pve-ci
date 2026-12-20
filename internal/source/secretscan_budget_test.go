package source

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
)

// 预算的三段钳制：小上传保底、中等按字节折算、大上传封顶（且乘法不溢出）。
func TestNewScanBudgetClamps(t *testing.T) {
	cases := []struct {
		name        string
		uploadBytes int64
		want        int64
	}{
		{"tiny-uses-floor", 1, budgetAbsoluteFloorNs},
		{"medium-linear", 1 << 20, (1 << 20) * budgetNsPerUploadByte},
		{"large-hits-cap", 100 << 20, budgetAbsoluteCapNs},
		{"overflow-is-capped", math.MaxInt64, budgetAbsoluteCapNs},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := newScanBudget(c.uploadBytes).maxNs; got != c.want {
				t.Fatalf("newScanBudget(%d).maxNs = %d, want %d", c.uploadBytes, got, c.want)
			}
		})
	}
}

// 变体正则的单价按「有没有字面前缀」分档：丢掉字面前缀是 134 倍的回归，
// 预算必须在编译期就按慢档计费，否则这种退化不会被发现。
func TestCompileRuleRates(t *testing.T) {
	fast := compileRule(secretRule{
		kind:     "fast",
		needles:  []string{"ghp_"},
		variants: []secretVariant{{prefix: "ghp_", body: `[a-z0-9]{20,}`}},
	})
	if len(fast.resNsPerByte) != 1 || fast.resNsPerByte[0] != variantScanNsPerByte {
		t.Fatalf("literal-prefix variant rate = %v, want %v", fast.resNsPerByte, variantScanNsPerByte)
	}
	slow := compileRule(secretRule{
		kind:     "slow",
		needles:  []string{"foo"},
		variants: []secretVariant{{prefix: "", body: `(?i)foo`}},
	})
	if p, _ := slow.res[0].LiteralPrefix(); p != "" {
		t.Fatalf("test rule must lack a literal prefix, got %q", p)
	}
	if len(slow.resNsPerByte) != 1 || slow.resNsPerByte[0] != variantScanNsPerByteSlow {
		t.Fatalf("no-prefix variant rate = %v, want %v", slow.resNsPerByte, variantScanNsPerByteSlow)
	}
}

// 预算阈值是精确边界：用的正是上限就放行，多 1ns 就失败关闭。
func TestScanBudgetBoundaryIsExact(t *testing.T) {
	body := strings.Repeat("xeyja.b.c!", 200) // 守卫否决路径：能触发尝试与否决附加费
	var used int64
	b := &scanBudget{maxNs: math.MaxInt64}
	if _, err := findSecretBudgeted(context.Background(), strings.NewReader(body), b); err != nil {
		t.Fatal(err)
	}
	used = b.usedNs
	if used <= 0 {
		t.Fatal("budget usage must be positive")
	}
	if _, err := findSecretBudgeted(context.Background(), strings.NewReader(body), &scanBudget{maxNs: used}); err != nil {
		t.Fatalf("exact budget must pass: %v", err)
	}
	if _, err := findSecretBudgeted(context.Background(), strings.NewReader(body), &scanBudget{maxNs: used - 1}); !errors.Is(err, ErrScanBudgetExceeded) {
		t.Fatalf("budget one ns short must fail closed, got %v", err)
	}
}
