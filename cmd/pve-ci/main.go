package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"example.local/pve-ci/internal/config"
	"example.local/pve-ci/internal/paths"
	"example.local/pve-ci/internal/pvetransport"
	"example.local/pve-ci/internal/templateverify"
	"example.local/pve-ci/internal/version"
)

func main() {
	showVersion := flag.Bool("version", false, "print CLI version and skill contract version")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: pve-ci [--version] <command> [flags]\ncommands: template verify\n")
	}
	flag.Parse()

	args := flag.Args()
	switch {
	case *showVersion:
		fmt.Printf("%s (contract %s)\n", version.Version, version.ContractVersion)
	case len(args) >= 2 && args[0] == "template" && args[1] == "verify":
		os.Exit(runTemplateVerify(args[2:]))
	default:
		flag.Usage()
		os.Exit(30)
	}
}

func loadConfig(displayPath string) (*config.Config, error) {
	return config.Load(displayPath)
}

func runTemplateVerify(args []string) int {
	fs := flag.NewFlagSet("template verify", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	_ = fs.Parse(args)

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "template verify: %v\n", err)
		return 40
	}
	tr := pvetransport.New(cfg)
	res, err := templateverify.Run(context.Background(), tr, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "template verify: %v\n", err)
		return 40
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	} else {
		for _, c := range res.Checks {
			state := "ok"
			if !c.OK {
				state = "FAIL"
			}
			fmt.Printf("%-14s %-4s %s\n", c.ID, state, c.Detail)
		}
	}
	if !res.OK() {
		return 40
	}
	return 0
}
