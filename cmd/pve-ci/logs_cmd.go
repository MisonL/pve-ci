// pve-ci logs：读封存归档（默认脱敏视图；--redacted=false 仅本机终端且打警告）。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/paths"
)

func runLogs(args []string) int {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	runID := fs.String("run-id", "", "run id")
	pinID := fs.String("pin", "", "pin archive (exempt from GC)")
	step := fs.String("step", "", "only steps/<step> files")
	jsonOut := fs.Bool("json", false, "output JSON")
	redacted := fs.Bool("redacted", true, "redact sensitive fields (default); --redacted=false only for local terminal")
	_ = fs.Parse(args)

	findArchive := func(id string) (string, error) {
		matches, err := filepath.Glob(filepath.Join(paths.StateDir(), "*", "*", "*", "*", id))
		if err != nil || len(matches) == 0 {
			return "", fmt.Errorf("archive for %s not found under %s", id, paths.StateDir())
		}
		return matches[0], nil
	}

	if *pinID != "" {
		dir, err := findArchive(*pinID)
		if err != nil {
			fmt.Fprintln(os.Stderr, "logs:", err)
			return 20
		}
		if err := os.WriteFile(filepath.Join(dir, ".pinned"), []byte("pinned\n"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "logs: pin:", err)
			return 20
		}
		fmt.Printf("pinned %s\n", *pinID)
		return 0
	}
	if *runID == "" {
		fmt.Fprintln(os.Stderr, "logs: --run-id or --pin required")
		return 30
	}
	if !*redacted {
		fmt.Fprintln(os.Stderr, "WARNING: unredacted output — local terminal only, never paste into tickets or public channels")
	}
	dir, err := findArchive(*runID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "logs:", err)
		return 20
	}
	if !archive.Sealed(dir) {
		fmt.Fprintln(os.Stderr, "logs: archive not sealed (still active?)")
		return 20
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "checksums.sha256"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "logs:", err)
		return 20
	}
	type fileOut struct {
		Path    string `json:"path"`
		Content string `json:"content,omitempty"`
	}
	var (
		files     []fileOut
		integrity = "ok"
	)
	for _, line := range strings.Split(strings.TrimSpace(string(manifest)), "\n") {
		parts := strings.SplitN(line, "  ", 2)
		if len(parts) != 2 {
			continue
		}
		rel := parts[1]
		if *step != "" && !strings.HasPrefix(rel, "steps/"+*step) {
			continue
		}
		b, err := archive.ReadSealed(dir, rel)
		if err != nil {
			integrity = "broken"
			files = append(files, fileOut{Path: rel})
			continue
		}
		if *redacted {
			b = archive.Redact(b)
		}
		files = append(files, fileOut{Path: rel, Content: string(b)})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"runId": *runID, "evidenceIntegrity": integrity, "files": files,
		})
	} else {
		fmt.Printf("runId=%s evidenceIntegrity=%s files=%d\n", *runID, integrity, len(files))
		for _, f := range files {
			fmt.Printf("--- %s ---\n%s\n", f.Path, f.Content)
		}
	}
	if integrity != "ok" {
		return 20
	}
	return 0
}
