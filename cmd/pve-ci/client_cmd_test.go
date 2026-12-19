package main

import (
	"flag"
	"testing"
)

// --token 旗标本身不再回落环境变量：Go 的 flag 包会把默认值写进 usage 文本，
// 默认值取自环境变量的话，--help 就会把 PAT 打进终端记录。回落改在 clientConfig 里做。
func TestPATFlagDefaultIsEmptyAndFlagWins(t *testing.T) {
	t.Setenv("PVE_CI_TOKEN", "env-pat-123")
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	p := patFlag(fs)
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if *p != "" {
		t.Fatalf("flag default must stay empty, got %q", *p)
	}

	fs2 := flag.NewFlagSet("t", flag.ContinueOnError)
	p2 := patFlag(fs2)
	if err := fs2.Parse([]string{"--token", "flag-pat"}); err != nil {
		t.Fatal(err)
	}
	if *p2 != "flag-pat" {
		t.Fatalf("flag must win: %q", *p2)
	}
}
