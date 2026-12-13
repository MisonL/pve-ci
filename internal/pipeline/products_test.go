package pipeline

import (
	"testing"
)

// N2：产物内容寻址存储不可寻址时，no_change 必须不成立。
func TestProductsAddressabilityBlocksNoChange(t *testing.T) {
	fx := newRunFx(t)
	if _, code := fx.run(t, RunOptions{}); code != 0 {
		t.Fatalf("run1 code=%d", code)
	}
	cachePath := fx.cachePath
	fx2 := newRunFxWithCache(t, cachePath)
	fx2.d.ProductsExist = func(string) bool { return false }
	v2, code2 := fx2.run(t, RunOptions{})
	if code2 == 5 || v2.Status == "no_change" {
		t.Fatal("unaddressable products must force a real run")
	}
	if fx2.w.index("clone") < 0 {
		t.Fatal("products-missing identity must cold-start")
	}
}
