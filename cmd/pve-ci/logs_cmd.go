// pve-ci logs：读封存归档（默认脱敏视图；--redacted=false 仅本机终端且打警告）。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/cliexit"
	"github.com/MisonL/pve-ci/internal/paths"
	"github.com/MisonL/pve-ci/internal/schema"
)

// errArchiveNotFound 是「这个 run id 下没有归档」，属于参数问题（30）；glob/IO 失败才是 infra（20）。
var errArchiveNotFound = errors.New("archive not found")

func logsArchiveExit(err error) int {
	if errors.Is(err, errArchiveNotFound) {
		return cliexit.SchemaInvalid
	}
	return cliexit.Infra
}

func runLogs(args []string) int {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	runID := fs.String("run-id", "", "run id")
	pinID := fs.String("pin", "", "pin archive (exempt from GC)")
	step := fs.String("step", "", "only steps/<step> files")
	jsonOut := fs.Bool("json", false, "output JSON")
	redacted := fs.Bool("redacted", true, "redact sensitive fields (default); --redacted=false only for local terminal")
	_ = fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if refuseV1VerbInServerMode("logs", "`pve-ci run logs --run-id <id> --step <s>`（server 侧归档）") {
		return 30
	}

	findArchive := func(id string) (string, error) {
		// run id 直接进 glob 模式：含通配符/路径分隔符的值会匹配到别的归档
		// （甚至跳出归档 namespace）。先按 run id 语法收口。
		if !schema.ValidRunID(id) {
			return "", fmt.Errorf("invalid run id %q", id)
		}
		matches, err := filepath.Glob(filepath.Join(paths.StateDir(), "*", "*", "*", "*", id))
		if err != nil {
			return "", fmt.Errorf("glob archives: %w", err)
		}
		if len(matches) == 0 {
			return "", fmt.Errorf("%w: %s under %s", errArchiveNotFound, id, paths.StateDir())
		}
		return matches[0], nil
	}

	if *pinID != "" {
		if !schema.ValidRunID(*pinID) {
			eprintln("logs: --pin:", fmt.Errorf("invalid run id %q", *pinID))
			return 30
		}
		dir, err := findArchive(*pinID)
		if err != nil {
			eprintln("logs:", err)
			return logsArchiveExit(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".pinned"), []byte("pinned\n"), 0o600); err != nil {
			eprintln("logs: pin:", err)
			return 20
		}
		if *jsonOut {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"pinned": *pinID})
		} else {
			fmt.Printf("pinned %s\n", *pinID)
		}
		return 0
	}
	if *runID == "" {
		eprintln("logs: --run-id or --pin required")
		return 30
	}
	if !schema.ValidRunID(*runID) {
		eprintln("logs: --run-id:", fmt.Errorf("invalid run id %q", *runID))
		return 30
	}
	if !*redacted {
		eprintln("WARNING: unredacted output — local terminal only, never paste into tickets or public channels")
	}
	dir, err := findArchive(*runID)
	if err != nil {
		eprintln("logs:", err)
		return logsArchiveExit(err)
	}
	if !archive.Sealed(dir) {
		eprintln("logs: archive not sealed (still active?)")
		return 20
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "checksums.sha256"))
	if err != nil {
		eprintln("logs:", err)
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
