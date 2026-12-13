package main

import (
	"flag"
	"fmt"
	"os"

	"example.local/pve-ci/internal/version"
)

func main() {
	showVersion := flag.Bool("version", false, "print CLI version and skill contract version")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: pve-ci [--version] <command> [flags]\ncommands arrive with later milestones (preflight/run/status/logs/reap/...)\n")
	}
	flag.Parse()
	if *showVersion {
		fmt.Printf("%s (contract %s)\n", version.Version, version.ContractVersion)
		return
	}
	flag.Usage()
	os.Exit(30)
}
