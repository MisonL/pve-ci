// precheck-wrapper：调度器 precheck 契约。就绪 exit 0；否则 exit 1 且写 durable alert。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/paths"
	"github.com/MisonL/pve-ci/internal/preflight"
	"github.com/MisonL/pve-ci/internal/pvetransport"
)

// wrapperOutput 是纯函数：Result → (exit code, alert JSON)。alert 逐项带 state/reason。
func wrapperOutput(res preflight.Result) (int, []byte) {
	res = redactPreflightResult(res)
	if res.Ready {
		return 0, nil
	}
	b, _ := json.Marshal(res)
	return 1, b
}

func redactPreflightResult(res preflight.Result) preflight.Result {
	res.Items = append([]preflight.Item(nil), res.Items...)
	for i := range res.Items {
		res.Items[i].Reason = string(archive.Redact([]byte(res.Items[i].Reason)))
	}
	return res
}

func runPrecheckWrapper(args []string) int {
	fs := flag.NewFlagSet("precheck-wrapper", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	ciFile := fs.String("ci-file", "ci.json", "project ci.json")
	cfgPath := fs.String("config", filepath.Join(paths.ConfigDir(), "default.json"), "config path")
	_ = fs.Parse(args)
	if rejectPositional(fs) {
		// 参数就是不对，不进入「不就绪」的告警路径：那是给调度器看的事实，不能拿来
		// 掩盖一次拼错的调用。
		return 30
	}

	cfg, err := loadConfig(*cfgPath)
	var res preflight.Result
	switch {
	case err != nil:
		// 配置读取失败同样是「不就绪」：包装器契约要求非 0 必带 alert，
		// 此前这里直接 return 1，调度器只看到跳过、看不到原因。
		eprintln("precheck-wrapper:", err)
		res = preflight.Result{Ready: false, Items: []preflight.Item{{ID: "config", State: "fail", Reason: string(archive.Redact([]byte(err.Error())))}}}
	default:
		res, err = preflight.Run(context.Background(), pvetransport.New(cfg), cfg, preflight.Options{
			Phase: "pre-run", OfflineSafe: true, Now: time.Now(),
			StateDir: paths.StateDir(), LedgerFile: paths.LedgerPath(), CIJSONPath: *ciFile,
		})
		if err != nil {
			res = preflight.Result{Ready: false, Items: []preflight.Item{{ID: "runtime", State: "fail", Reason: string(archive.Redact([]byte(err.Error())))}}}
		}
	}
	res = redactPreflightResult(res)
	code, alert := wrapperOutput(res)
	if alert != nil {
		if _, werr := writeAlertJSON(paths.AlertsDir(), alert, time.Now()); werr != nil {
			eprintln("precheck-wrapper: write alert:", werr)
		}
	}
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(res)
	} else {
		for _, it := range res.Items {
			fmt.Printf("%-14s %-8s %s\n", it.ID, it.State, it.Reason)
		}
	}
	return code
}
