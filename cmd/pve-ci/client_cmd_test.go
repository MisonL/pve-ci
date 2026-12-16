package main

import (
	"flag"
	"testing"
)

// --token 没给时回落到 PVE_CI_TOKEN，CI 里不必把凭据写进命令行。
func TestPATFlagFallsBackToEnv(t *testing.T) {
	t.Setenv("PVE_CI_TOKEN", "env-pat-123")
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	p := patFlag(fs)
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if *p != "env-pat-123" {
		t.Fatalf("token = %q", *p)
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
