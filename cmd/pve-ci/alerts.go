package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/MisonL/pve-ci/internal/archive"
	"github.com/MisonL/pve-ci/internal/supervisor"
)

// alertFileName 生成唯一文件名（时间戳 + 随机后缀）：调度器与 supervisor 同秒触发时
// 按秒命名会互相覆盖，先到的告警就再也投递不出去。
func alertFileName(now time.Time) string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d-%d.json", now.Unix(), time.Now().UnixNano())
	}
	return fmt.Sprintf("%d-%s.json", now.Unix(), hex.EncodeToString(b[:]))
}

// writeAlertJSON 把告警原文落成 durable alert 文件（deploy/scheduler/watch-alerts.sh 的输入），
// 返回文件路径；任何失败都返回错误，调用方不得静默。
func writeAlertJSON(dir string, body []byte, now time.Time) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	body = archive.Redact(body)
	name := filepath.Join(dir, alertFileName(now))
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	if _, werr := f.Write(append(body, '\n')); werr != nil {
		_ = f.Close()
		return "", werr
	}
	if cerr := f.Close(); cerr != nil {
		return "", cerr
	}
	return name, nil
}

// persistSupervisorAlerts 把 supervisor tick 的告警落盘；无告警时不产生文件。
func persistSupervisorAlerts(stateDir string, rep supervisor.Report, now time.Time) error {
	if len(rep.Alerts) == 0 {
		return nil
	}
	body, err := json.Marshal(struct {
		Source string    `json:"source"`
		TS     time.Time `json:"ts"`
		Alerts []string  `json:"alerts"`
	}{"supervisor", now.UTC(), rep.Alerts})
	if err != nil {
		return err
	}
	_, err = writeAlertJSON(filepath.Join(stateDir, "alerts"), body, now)
	return err
}
