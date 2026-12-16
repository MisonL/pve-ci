package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/MisonL/pve-ci/internal/pvetransport"
)

func testTime() time.Time { return time.Date(2026, 12, 13, 2, 30, 0, 0, time.UTC) }

// 核心不绑定任何项目：runID 的项目段必须从 ci.Project 派生且符合传输层 schema。
func TestRunIDFromArbitraryProject(t *testing.T) {
	cases := map[string]string{
		"acme-widgets":      "acme",
		"DemoApp_Uninst":    "demoapp",
		"项目甲":               "proj",
		"":                  "proj",
		"a":                 "a",
		"very-long-project": "very",
	}
	for project, wantSlug := range cases {
		if got := slugFromProject(project); got != wantSlug {
			t.Errorf("slugFromProject(%q) = %q, want %q", project, got, wantSlug)
		}
	}
	rid := makeRunID(testTime(), "acme-widgets", "abcd")
	if err := pvetransport.ValidRunID(rid); err != nil {
		t.Fatalf("runID %q must satisfy transport schema: %v", rid, err)
	}
}

// 回归护栏：cmd/ 与 internal/ 的生产代码不得出现任何具体项目名（防止再次绑定）。
func TestNoProjectBindingInCore(t *testing.T) {
	forbidden := regexp.MustCompile(`(?i)demoapp`)
	roots := []string{".", filepath.Join("..", "..", "internal"), filepath.Join("..", "..", "scripts")}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			b, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			if forbidden.Match(b) {
				t.Errorf("core file %s binds to a specific project (demoapp)", p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
