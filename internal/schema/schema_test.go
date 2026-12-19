package schema_test

import (
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/schema"
	"github.com/MisonL/pve-ci/internal/testutil"
)

func TestIdentifierSchema(t *testing.T) {
	slug := map[string]bool{
		"demo-app": true, "Demo": false, "a..b": false, "-lead": false, strings.Repeat("a", 65): false,
	}
	for s, ok := range slug {
		if schema.ValidProjectSlug(s) != ok {
			t.Fatalf("slug %q => %v", s, schema.ValidProjectSlug(s))
		}
	}
	run := map[string]bool{
		"20261216T010203-demo-abcd": true, "20261216T010203-demo-ABCD": false,
		"20261216T010203-demoapp-abcd": true, "20261216T010203-hellowin-abcd": true,
		"20261216T010203-hello-win-abcd": false,
		"20261216T010203-demo-abcd1234":  true, // 32 bit 随机后缀（新生成格式）
		"20261216T010203-demo-abcd12345": false,
	}
	for s, ok := range run {
		if schema.ValidRunID(s) != ok {
			t.Fatalf("run %q => %v", s, schema.ValidRunID(s))
		}
	}
	cl := map[string]bool{"c1": true, "C1": false, strings.Repeat("a", 33): false}
	for s, ok := range cl {
		if schema.ValidClusterID(s) != ok {
			t.Fatalf("cluster %q => %v", s, schema.ValidClusterID(s))
		}
	}
	for _, bad := range []string{"abc", strings.Repeat("g", 64), strings.ToUpper(testutil.Hex64("x"))} {
		if schema.ValidHex64(bad) {
			t.Fatalf("hex %q must be invalid", bad)
		}
	}
	if !schema.ValidHex64(testutil.Hex64("ok")) {
		t.Fatal("hex64 must be valid")
	}
}
