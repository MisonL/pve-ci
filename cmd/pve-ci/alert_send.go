// pve-ci alert-send：把 `pve-ci watch` 从 stdin 交来的告警 JSON 投到 webhook。
//
// 投递目标**只从文件读**（`--url-file` 或 `PVE_CI_ALERT_URL_FILE`），故意不提供 `--url`：
// 企微机器人这类通道的 key 就写在 URL 里，走 argv 会被 `ps` 与 journal 记到，而 watch 本来
// 就把投递失败原样写进 journal。同理，本命令报错时只回显 scheme://host，不透出完整 URL。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"

	"strings"
	"time"
	"unicode/utf8"

	"github.com/MisonL/pve-ci/internal/archive"
)

const (
	alertMaxInput     = 1 << 20 // 1 MiB：告警正文该是小的结构化 JSON，超了说明接错了对象
	alertMaxResponse  = 4 << 10
	alertWecomContent = 4000 // 企微正文上限 4096 字节（官方「消息推送配置说明」：
	// https://developer.work.weixin.qq.com/document/path/99110，2026-12-25 取），留出余量
)

const alertEllipsis = "…"

func newAlertSendFlags() *flag.FlagSet {
	fs, _, _, _ := newAlertSend()
	return fs
}

func newAlertSend() (*flag.FlagSet, *string, *string, *time.Duration) {
	fs := flag.NewFlagSet("alert-send", flag.ExitOnError)
	urlFile := fs.String("url-file", os.Getenv("PVE_CI_ALERT_URL_FILE"), "存放 webhook URL 的文件（属凭据，建议 0600）；也可用 PVE_CI_ALERT_URL_FILE")
	format := fs.String("format", os.Getenv("PVE_CI_ALERT_FORMAT"), "json（原文透传，默认）| wecom（包成企微群机器人的 markdown）")
	timeout := fs.Duration("timeout", 20*time.Second, "整次投递的超时")
	return fs, urlFile, format, timeout
}

// alertReadURL 取出投递目标。文件里允许注释与空行，取第一条非空非注释行。
func alertReadURL(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读投递目标 %s: %w", path, err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		u, perr := url.Parse(line)
		if perr != nil {
			return "", fmt.Errorf("%s 里的 URL 不合法", path)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return "", fmt.Errorf("投递目标只接受 http/https（收到 scheme %q）", u.Scheme)
		}
		if u.Host == "" {
			return "", fmt.Errorf("%s 里的 URL 缺少主机名", path)
		}
		if fi, serr := os.Stat(path); serr == nil && fi.Mode().Perm()&0o007 != 0 {
			eprintf("alert-send: 警告：%s 对其他用户可读（%o）——URL 带 key 时它就是凭据\n", path, fi.Mode().Perm())
		}
		return line, nil
	}
	return "", fmt.Errorf("%s 里没有 URL", path)
}

// alertHostOnly 把 URL 收成 scheme://host：报错与日志只到这一层，path 与 query 都不出。
func alertHostOnly(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<投递目标>"
	}
	return u.Scheme + "://" + u.Host
}

// alertScrub 把文本里出现的完整 URL 换成 scheme://host。
// Go 的 http 错误串会带上请求 URL（含 query 里的 key），所以这层不能省。
func alertScrub(s, rawURL string) string {
	if rawURL != "" {
		s = strings.ReplaceAll(s, rawURL, alertHostOnly(rawURL))
	}
	return s
}

// alertWecomBody 按企微群机器人的 markdown 结构包正文。
func alertWecomBody(probe map[string]any) ([]byte, error) {
	title, _ := probe["summary"].(string)
	if strings.TrimSpace(title) == "" {
		if ok, _ := probe["ok"].(bool); ok {
			title = "pve-ci watch: 已恢复"
		} else {
			title = "pve-ci watch: 发现故障"
		}
	}
	lines := []string{"## " + title}
	if at, _ := probe["checkedAt"].(string); at != "" {
		lines = append(lines, "检查时间 "+at)
	}
	if srv, ok := probe["server"].(map[string]any); ok {
		status, _ := srv["status"].(string)
		ver, _ := srv["version"].(string)
		contract, _ := srv["contract"].(string)
		lines = append(lines, fmt.Sprintf("服务端 %s / %s / contract %s", status, ver, contract))
	}
	if list, ok := probe["findings"].([]any); ok && len(list) > 0 {
		lines = append(lines, "", "**findings**")
		for _, it := range list {
			f, _ := it.(map[string]any)
			code, _ := f["code"].(string)
			level, _ := f["level"].(string)
			detail, _ := f["detail"].(string)
			lines = append(lines, fmt.Sprintf("- %s `%s` %s", level, code, detail))
		}
	}
	content := truncateRunes(strings.Join(lines, "\n"), alertWecomContent)
	b, err := json.Marshal(map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]any{"content": content},
	})
	if err != nil {
		return nil, fmt.Errorf("组装企微正文: %w", err)
	}
	return b, nil
}

// truncateRunes 按字节上限截断，但退到 rune 起始处：中文三字节，硬切会留下半个字，
// 值班系统里显示成乱码比少那几行信息更糟。
func truncateRunes(s string, max int) string {
	b := []byte(s)
	if len(b) <= max {
		return s
	}
	cut := max - len(alertEllipsis)
	if cut < 0 {
		cut = 0
	}
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}
	return string(b[:cut]) + alertEllipsis
}

func runAlertSend(args []string) int {
	fs, urlFile, format, timeout := newAlertSend()
	_ = fs.Parse(args)
	if *format == "" {
		*format = "json"
	}
	switch *format {
	case "json", "wecom":
	default:
		eprintf("alert-send: 未知 --format %q（只支持 json|wecom）\n", *format)
		return 30
	}
	if strings.TrimSpace(*urlFile) == "" {
		eprintln("alert-send: 没有投递目标：给 --url-file <文件>（或设 PVE_CI_ALERT_URL_FILE），文件里写一行 webhook URL")
		return 30
	}
	raw, rerr := io.ReadAll(io.LimitReader(stdinReader, alertMaxInput+1))
	if rerr != nil {
		eprintf("alert-send: 读 stdin: %v\n", rerr)
		return 30
	}
	if len(raw) > alertMaxInput {
		eprintf("alert-send: 输入超过 %d 字节，拒绝投递\n", alertMaxInput)
		return 30
	}
	body := bytes.TrimSpace(raw)
	if len(body) == 0 {
		eprintln("alert-send: stdin 是空的。投递命令必须读 stdin——不读就是投出空正文还报成功")
		return 30
	}
	var probe map[string]any
	if json.Unmarshal(body, &probe) != nil {
		eprintln("alert-send: stdin 不是 JSON 对象，拒绝投递（期望 `pve-ci watch` 输出的那帧结论）")
		return 30
	}
	target, uerr := alertReadURL(*urlFile)
	if uerr != nil {
		eprintf("alert-send: %v\n", uerr)
		return 30
	}
	payload := body
	if *format == "wecom" {
		if payload, uerr = alertWecomBody(probe); uerr != nil {
			eprintf("alert-send: %v\n", uerr)
			return 30
		}
	}
	// 出站前过一遍与本 CLI 出口同源的脱敏：watch 的 finding detail 里带着内网地址与服务名
	// （`server_unreachable` 会写 https://<控制器地址>:8165），照原样投给云上 IM 就等于开了
	// 第二条外泄通道。结论码、级别与「哪一项坏了」都保留，只擦地址/凭据类内容。
	payload = archive.Redact(payload)

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if rerr != nil {
		eprintf("alert-send: 构造请求失败: %v\n", alertScrub(rerr.Error(), target))
		return 30
	}
	req.Header.Set("Content-Type", "application/json")
	resp, herr := (&http.Client{Timeout: *timeout}).Do(req)
	if herr != nil {
		eprintf("alert-send: 投递失败: %s（目标 %s）\n", alertScrub(herr.Error(), target), alertHostOnly(target))
		return 20
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, alertMaxResponse))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		eprintf("alert-send: 通道返回 HTTP %d（目标 %s）: %s\n",
			resp.StatusCode, alertHostOnly(target), truncateForLog(alertScrub(string(respBody), target), 200))
		return 20
	}
	// 企微这类通道失败时 HTTP 仍是 200，真结论在 body 的 errcode 里。只看状态码会把
	// 「没人收得到」记成已投递，watch 随即更新去重时间，这条故障从此静音。
	if *format == "wecom" {
		var wr struct {
			Errcode int    `json:"errcode"`
			Errmsg  string `json:"errmsg"`
		}
		if json.Unmarshal(respBody, &wr) == nil && wr.Errcode != 0 {
			eprintf("alert-send: 通道拒收 errcode=%d errmsg=%s（URL 里的 key 可能已失效）；HTTP 200 不等于已投递\n",
				wr.Errcode, truncateForLog(wr.Errmsg, 120))
			return 20
		}
	}
	fmt.Println("alert-send: delivered")
	return 0
}
