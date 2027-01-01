// Package client 是 pve-ci server 的 HTTP 客户端（CLI 与测试共用）。
package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	BaseURL string
	CACert  string
	Token   string // cookie 会话 token
	CSRF    string
	Bearer  string // PAT
}

type Client struct {
	base   string
	hc     *http.Client
	token  string
	csrf   string
	bearer string
}

// Error 是服务端错误体 {"code","message"}。
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s (HTTP %d)", e.Code, e.Message, e.Status)
}

// 传输层超时：连接与 TLS 握手兜底读超时；响应头超时必须大于服务端 /wait 的
// 最长挂起（120s），否则正常的 wait 会被自己掐断。http.Client.Timeout 保持 0——
// 它管整个请求（含读 body），会把长日志/产物流和 256MiB 上传拦腰截断。
// 声明成变量只为测试能缩短它们验证行为。
var (
	dialTimeout           = 10 * time.Second
	tlsHandshakeTimeout   = 10 * time.Second
	responseHeaderTimeout = 180 * time.Second
	// 非流式请求（do/json 整包读 body）的单次总时限。ResponseHeaderTimeout 只覆盖到响应头；
	// 服务端 GC 暂停或代理半死连接时 readCapped(resp.Body) 会永久阻塞。调用方自带 deadline
	// （WaitRun 每轮预算）时以调用方为准。流式路径（日志/归档下载、256MiB 上传）不走 do。
	bodyReadTimeout = 2 * time.Minute
)

// isLoopbackHost 判断 host 是否只指向本机：spec 只允许明文 HTTP 到 127.0.0.1 做本地调试。
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("client: bad server URL %q", cfg.BaseURL)
	}
	// 明文 HTTP 只允许回环（本地调试）：口令、PAT 与 session cookie 不能经明文发往远端；
	// 服务端自己也拒绝非回环明文监听，但 TLS 终止反代场景下拼错 https 为 http 时客户端
	// 不给任何提示，会直接把口令发出去。
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return nil, fmt.Errorf("client: refusing plaintext http:// to non-loopback host %q; use https:// (http://127.0.0.1 is allowed for local debugging)", u.Host)
		}
	default:
		return nil, fmt.Errorf("client: unsupported server URL scheme %q in %q", u.Scheme, cfg.BaseURL)
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.CACert != "" {
		pem, rerr := os.ReadFile(cfg.CACert)
		if rerr != nil {
			return nil, fmt.Errorf("client: read CA: %w", rerr)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("client: no certificates in CA file")
		}
		tlsCfg.RootCAs = pool
	}
	tr := &http.Transport{
		TLSClientConfig:       tlsCfg,
		DialContext:           (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ResponseHeaderTimeout: responseHeaderTimeout,
	}
	return &Client{
		base:  strings.TrimSuffix(cfg.BaseURL, "/"),
		hc:    &http.Client{Transport: tr},
		token: cfg.Token, csrf: cfg.CSRF, bearer: cfg.Bearer,
	}, nil
}

func (c *Client) newReq(ctx context.Context, method, path string, body []byte, contentType string, extra map[string]string) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil && contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.token != "" {
		req.AddCookie(&http.Cookie{Name: "pve_ci_session", Value: c.token})
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		if c.csrf != "" {
			req.Header.Set("X-CSRF-Token", c.csrf)
		}
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	return req, nil
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, contentType string, extra map[string]string) (*http.Response, []byte, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, bodyReadTimeout)
		defer cancel()
	}
	req, err := c.newReq(ctx, method, path, body, contentType, extra)
	if err != nil {
		return nil, nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := readCapped(resp.Body, 64<<20)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= 400 {
		ce := &Error{Status: resp.StatusCode}
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &e) == nil && e.Code != "" {
			ce.Code, ce.Message = e.Code, e.Message
		} else {
			ce.Code, ce.Message = "http_error", strings.TrimSpace(string(data))
		}
		return resp, data, ce
	}
	return resp, data, nil
}

func (c *Client) json(ctx context.Context, method, path string, v any, extra map[string]string) ([]byte, error) {
	var body []byte
	if v != nil {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		body = b
	}
	_, data, err := c.do(ctx, method, path, body, "application/json", extra)
	return data, err
}

// Login 建立 cookie 会话并更新客户端凭据。
func (c *Client) Login(ctx context.Context, name, password string) (string, string, error) {
	data, err := c.json(ctx, http.MethodPost, "/v1/login", map[string]string{"name": name, "password": password},
		map[string]string{"X-PVE-CI-Client": "cli"})
	if err != nil {
		return "", "", err
	}
	var out struct {
		Token string `json:"token"`
		CSRF  string `json:"csrf"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", "", fmt.Errorf("login: response is not JSON: %w", err)
	}
	if out.Token == "" {
		// 空 cookie 存进会话后，每个后续请求都以 401 收场，而 CLI 已经说了 "logged in"。
		return "", "", errors.New("login: server issued an empty session token")
	}
	c.token, c.csrf = out.Token, out.CSRF
	return out.Token, out.CSRF, nil
}

func (c *Client) Logout(ctx context.Context) error {
	_, _, err := c.do(ctx, http.MethodPost, "/v1/logout", nil, "", nil)
	return err
}

// MaxSourceBytes 读服务端的快照上传上限。取不到就报错：调用方不能把 0 理解成「不限」，
// 那会让它照旧把超限文件整份传上去。
func (c *Client) MaxSourceBytes(ctx context.Context) (int64, error) {
	data, err := c.json(ctx, http.MethodGet, "/v1/limits", nil, nil)
	if err != nil {
		return 0, err
	}
	var out struct {
		SourceBytes int64 `json:"sourceBytes"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return 0, fmt.Errorf("limits: response is not JSON: %w", err)
	}
	if out.SourceBytes <= 0 {
		return 0, errors.New("limits: server reported no source byte limit")
	}
	return out.SourceBytes, nil
}

// UploadSnapshot 流式上传 tar；返回 (tarSha, contentSha)。
func (c *Client) UploadSnapshot(ctx context.Context, project string, r io.Reader) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/source-snapshots", r)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/x-tar")
	req.Header.Set("X-Project", project)
	// 文件输入带 Content-Length，服务端可在读 body 前直接 413。
	if f, ok := r.(interface{ Stat() (os.FileInfo, error) }); ok {
		if fi, serr := f.Stat(); serr == nil && fi.Mode().IsRegular() {
			req.ContentLength = fi.Size()
		}
	}
	if c.token != "" {
		req.AddCookie(&http.Cookie{Name: "pve_ci_session", Value: c.token})
	}
	if c.csrf != "" {
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	data, _ := readCapped(resp.Body, 1<<20)
	if resp.StatusCode >= 400 {
		ce := &Error{Status: resp.StatusCode, Code: "snapshot_upload"}
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &e) == nil && e.Code != "" {
			ce.Code, ce.Message = e.Code, e.Message
		} else {
			ce.Message = strings.TrimSpace(string(data))
		}
		return "", "", ce
	}
	var out struct {
		TarSHA     string `json:"tarSha"`
		ContentSHA string `json:"contentSha"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", "", err
	}
	return out.TarSHA, out.ContentSHA, nil
}

type RunRef struct {
	RunID      string `json:"runId"`
	State      string `json:"state"`
	AttachedTo string `json:"attachedTo"`
	Created    bool   `json:"created"`
}

// maxSubmitPriority 与服务端 internal/server.maxRunPriority 同值：调度公式 eff 的封顶就是 10。
const maxSubmitPriority = 10

// SubmitRun 提交 run；Idempotency-Key 必填，202=首次、200=幂等重放。
func (c *Client) SubmitRun(ctx context.Context, project, tarSHA, configSHA string, flags any, idem string, priority int) (*RunRef, error) {
	// 负数直接报错、不发请求：服务端对显式负值回 422 bad_priority，客户端悄悄丢掉字段
	// 等于把调用者的意图改成「默认优先级」，那是伪造成功。
	if priority < 0 {
		return nil, fmt.Errorf("client: negative priority %d (want 0-%d)", priority, maxSubmitPriority)
	}
	body := map[string]any{"project": project, "tarSha": tarSHA, "configSha": configSHA}
	if flags != nil {
		body["flags"] = flags
	}
	// 只在显式给了优先级时带这个字段：服务端对未知字段一律 400，静默带上会让默认
	// 提交路径打在还没升级的旧服务端上。
	if priority > 0 {
		body["priority"] = priority
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	resp, data, err := c.do(ctx, http.MethodPost, "/v1/runs", raw, "application/json", map[string]string{"Idempotency-Key": idem})
	if err != nil {
		return nil, err
	}
	var out RunRef
	if jerr := json.Unmarshal(data, &out); jerr != nil {
		return nil, jerr
	}
	out.Created = resp.StatusCode == http.StatusAccepted
	return &out, nil
}

// runPath 把 run id 当作单个路径段转义后拼成 /v1/runs/<id>。
// id 来自 CLI 参数与 API 输入，不转义时含 "/" 或 ".." 的值会改写路由，打到别的端点。
func runPath(id string) string { return "/v1/runs/" + url.PathEscape(id) }

// projectPath 把项目 id 作为一个路径段转义：含 "/" 或 ".." 的项目 id 不转义会改写路由。
func projectPath(id string) string { return "/v1/projects/" + url.PathEscape(id) }

// ListRuns 按项目列 run；limit<=0 时不带参数，由服务端用自己的默认窗口。
func (c *Client) ListRuns(ctx context.Context, project string, limit int) ([]byte, error) {
	return c.ListRunsPage(ctx, project, limit, 0)
}

// ListRunsPage 取一页 run 列表；offset<0 视为 0。
func (c *Client) ListRunsPage(ctx context.Context, project string, limit, offset int) ([]byte, error) {
	path := "/v1/runs?project=" + url.QueryEscape(project)
	if limit > 0 {
		path += "&limit=" + strconv.Itoa(limit)
	}
	if offset > 0 {
		path += "&offset=" + strconv.Itoa(offset)
	}
	return c.json(ctx, http.MethodGet, path, nil, nil)
}

func (c *Client) GetRun(ctx context.Context, id string) ([]byte, error) {
	return c.json(ctx, http.MethodGet, runPath(id), nil, nil)
}

// WaitRun 轮询 /wait：服务端单次最多等 waitMax（2 分钟），返回 408 时在总超时内重试。
func (c *Client) WaitRun(ctx context.Context, id string, timeout time.Duration) ([]byte, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		remain := time.Until(deadline)
		if remain <= 0 {
			return nil, fmt.Errorf("wait: run still in progress after %s", timeout)
		}
		secs := int(remain.Seconds())
		if secs < 1 {
			secs = 1
		}
		if secs > 120 {
			secs = 120
		}
		// 单次请求不能超出调用方给的总预算：否则服务端挂住时这里会无限等，
		// 总超时只在两次请求之间被检查。留 30s 余量给服务端 120s 挂起 + 响应传输。
		budget := time.Duration(secs)*time.Second + 30*time.Second
		if remain < budget {
			budget = remain
		}
		reqCtx, cancel := context.WithTimeout(ctx, budget)
		b, err := c.json(reqCtx, http.MethodGet, fmt.Sprintf("%s/wait?timeout=%d", runPath(id), secs), nil, nil)
		timedOut := err != nil && time.Until(deadline) <= 0
		cancel()
		if err == nil {
			return b, nil
		}
		var ce *Error
		if errors.As(err, &ce) && ce.Status == http.StatusRequestTimeout && ce.Code == "wait_timeout" {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		if timedOut {
			return nil, fmt.Errorf("wait: run still in progress after %s", timeout)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// 单次请求超时（服务端挂住超过 120s+30s）但总预算还在：继续下一轮。
		if errors.Is(err, context.DeadlineExceeded) {
			continue
		}
		return nil, err
	}
}

// Events 拉取 run 的完整事件流：服务端按页返回（limit 默认 1000，X-Next-After 给续读游标），
// 客户端必须跟到最后一页再合并——只取第一页会让长 run 的事件流"缺后半段"而无人察觉。
func (c *Client) Events(ctx context.Context, id string) ([]byte, error) {
	all := []json.RawMessage{}
	after := int64(0)
	for {
		p := runPath(id) + "/events?limit=1000"
		if after > 0 {
			p += "&after=" + strconv.FormatInt(after, 10)
		}
		resp, data, err := c.do(ctx, http.MethodGet, p, nil, "", nil)
		if err != nil {
			return nil, err
		}
		var page []json.RawMessage
		if err := json.Unmarshal(data, &page); err != nil {
			return nil, fmt.Errorf("events page: %w", err)
		}
		all = append(all, page...)
		next := resp.Header.Get("X-Next-After")
		if next == "" {
			break
		}
		n, perr := strconv.ParseInt(next, 10, 64)
		if perr != nil || n <= after || len(page) == 0 {
			return nil, fmt.Errorf("events pagination did not advance (next=%q)", next)
		}
		after = n
	}
	return json.Marshal(all)
}

func (c *Client) Cancel(ctx context.Context, id string) ([]byte, error) {
	return c.json(ctx, http.MethodPost, runPath(id)+"/cancel", nil, nil)
}

// ListProjects 取调用方可见的项目（服务端对非 org 管理员只回自己参与的条目）。
// agent 需要它来发现项目 id：`run list --project <拼错的名字>` 只回空数组，不报错。
func (c *Client) ListProjects(ctx context.Context) ([]byte, error) {
	return c.json(ctx, http.MethodGet, "/v1/projects", nil, nil)
}

func (c *Client) CreateProject(ctx context.Context, id, name string) ([]byte, error) {
	return c.json(ctx, http.MethodPost, "/v1/projects", map[string]string{"id": id, "name": name}, nil)
}

// ListMembers 列项目成员（需 manage_members 或 org 管理员）。
func (c *Client) ListMembers(ctx context.Context, project string) ([]byte, error) {
	return c.json(ctx, http.MethodGet, projectPath(project)+"/members", nil, nil)
}

// AddMember 把账号加进项目并给项目角色。
func (c *Client) AddMember(ctx context.Context, project, userID, role string) ([]byte, error) {
	return c.json(ctx, http.MethodPost, projectPath(project)+"/members",
		map[string]string{"userId": userID, "role": role}, nil)
}

// RemoveMember 把账号移出项目；它的 PAT 不会因此作废，但要等令牌到期或显式吊销。
func (c *Client) RemoveMember(ctx context.Context, project, userID string) error {
	_, _, err := c.do(ctx, http.MethodDelete, projectPath(project)+"/members/"+url.PathEscape(userID), nil, "", nil)
	return err
}

func (c *Client) DeleteProject(ctx context.Context, id string) error {
	_, _, err := c.do(ctx, http.MethodDelete, projectPath(id), nil, "", nil)
	return err
}

// ProjectImpact 读删除会带走的行数（预览用，纯读）。
func (c *Client) ProjectImpact(ctx context.Context, id string) ([]byte, error) {
	return c.json(ctx, http.MethodGet, projectPath(id)+"/impact", nil, nil)
}

func (c *Client) AddCluster(ctx context.Context, id, node string) ([]byte, error) {
	return c.json(ctx, http.MethodPost, "/v1/admin/clusters", map[string]string{"id": id, "node": node}, nil)
}

func (c *Client) PublishConfig(ctx context.Context, project string, raw []byte) (string, error) {
	data, err := c.json(ctx, http.MethodPost, projectPath(project)+"/ci-configs", json.RawMessage(raw), nil)
	if err != nil {
		return "", err
	}
	var out struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("config publish: response is not JSON: %w", err)
	}
	if out.SHA == "" {
		return "", errors.New("config publish: server returned no config sha")
	}
	return out.SHA, nil
}

func (c *Client) CreateToken(ctx context.Context, project, role string) (id, token string, err error) {
	// 建令牌是铸凭据：带幂等键，HTTP 层重试不会铸出第二枚 PAT。
	key := make([]byte, 8)
	_, _ = rand.Read(key)
	data, err := c.json(ctx, http.MethodPost, projectPath(project)+"/tokens", map[string]string{"role": role},
		map[string]string{"Idempotency-Key": "token-" + hex.EncodeToString(key)})
	if err != nil {
		return "", "", err
	}
	var out struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", "", fmt.Errorf("token create: response is not JSON: %w", err)
	}
	if out.ID == "" || out.Token == "" {
		// 拿不到明文就当失败：否则会打印 "token=" 并退 0，调用方以为铸出了一枚 PAT。
		return "", "", errors.New("token create: server returned no token")
	}
	return out.ID, out.Token, nil
}

func (c *Client) ListTokens(ctx context.Context, project string) ([]byte, error) {
	return c.json(ctx, http.MethodGet, projectPath(project)+"/tokens", nil, nil)
}

func (c *Client) RevokeToken(ctx context.Context, project, id string) error {
	_, _, err := c.do(ctx, http.MethodDelete, projectPath(project)+"/tokens/"+url.PathEscape(id), nil, "", nil)
	return err
}

func (c *Client) AdminCreateUser(ctx context.Context, name, password, role string) (string, error) {
	data, err := c.json(ctx, http.MethodPost, "/v1/admin/users",
		map[string]string{"name": name, "password": password, "orgRole": role}, nil)
	if err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("user add: response is not JSON: %w", err)
	}
	if out.ID == "" {
		return "", errors.New("user add: server returned no user id")
	}
	return out.ID, nil
}

// userPath 把用户 id 作为单个路径段转义：id 来自 CLI 参数，含 "/" 时不转义会改写路由。
func userPath(id string) string { return "/v1/admin/users/" + url.PathEscape(id) }

// ListUsers 列组织账号（仅组织管理员）。
// WhoAmI 取当前凭据的身份（PAT 时含 scoped 项目与角色）。
func (c *Client) WhoAmI(ctx context.Context) ([]byte, error) {
	return c.json(ctx, http.MethodGet, "/v1/me", nil, nil)
}

// ChangeOwnPassword 自助轮换口令；成功后当前会话与该账号的全部 PAT 都会被服务端吊销。
func (c *Client) ChangeOwnPassword(ctx context.Context, current, password string) ([]byte, error) {
	return c.json(ctx, http.MethodPost, "/v1/me/password",
		map[string]string{"currentPassword": current, "password": password}, nil)
}

func (c *Client) ListUsers(ctx context.Context) ([]byte, error) {
	return c.json(ctx, http.MethodGet, "/v1/admin/users", nil, nil)
}

// DisableUser 停用账号并吊销其会话与 PAT。
func (c *Client) DisableUser(ctx context.Context, id string) ([]byte, error) {
	return c.json(ctx, http.MethodPost, userPath(id)+"/disable", nil, nil)
}

// EnableUser 重新启用被停用的账号（既有会话/PAT 不会恢复，需重新登录）。
func (c *Client) EnableUser(ctx context.Context, id string) ([]byte, error) {
	return c.json(ctx, http.MethodPost, userPath(id)+"/enable", nil, nil)
}

// SetUserPassword 由组织管理员重置口令（服务端同时吊销既有凭据）。
func (c *Client) SetUserPassword(ctx context.Context, id, password string) ([]byte, error) {
	return c.json(ctx, http.MethodPost, userPath(id)+"/password", map[string]string{"password": password}, nil)
}

func (c *Client) Reap(ctx context.Context, execute bool) ([]byte, error) {
	path := "/v1/admin/reap"
	if execute {
		path += "?execute=true"
	}
	return c.json(ctx, http.MethodPost, path, nil, nil)
}

func (c *Client) Capacity(ctx context.Context) ([]byte, error) {
	return c.json(ctx, http.MethodGet, "/v1/capacity", nil, nil)
}

// Audit 读审计流水；project 为空取全局视图（仅组织管理员），否则取该项目视图。
func (c *Client) Audit(ctx context.Context, project string) ([]byte, error) {
	path := "/v1/audit"
	if project != "" {
		path += "?project=" + url.QueryEscape(project)
	}
	return c.json(ctx, http.MethodGet, path, nil, nil)
}

// AdminTokens 清点全组织的项目 PAT（仅 org 管理员）；`token list --all` 用它回答
// 「一共发了几枚、属于谁、什么时候过期」。
func (c *Client) AdminTokens(ctx context.Context) ([]byte, error) {
	return c.json(ctx, http.MethodGet, "/v1/admin/tokens", nil, nil)
}

// ListConfigs 列出项目已发布的 ci.json 版本（sha 与时间）。runner 提交 run 必须带
// configSha，而它读不到配置原文也不需要——服务端只在调用者可发布配置时才回 raw。
func (c *Client) ListConfigs(ctx context.Context, project string, limit, offset int) ([]byte, error) {
	path := projectPath(project) + "/ci-configs"
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	return c.json(ctx, http.MethodGet, path, nil, nil)
}

// ServerInfo 读服务端的就绪探针（版本、契约号、degraded）。它不需要凭据：agent 接入
// 的第一步、以及排障时「先确认对的是哪台 server」都走它。
func (c *Client) ServerInfo(ctx context.Context) ([]byte, error) {
	return c.json(ctx, http.MethodGet, "/readyz", nil, nil)
}

func (c *Client) Clusters(ctx context.Context) ([]byte, error) {
	return c.json(ctx, http.MethodGet, "/v1/clusters", nil, nil)
}

// readCapped 读取至多 max 字节；超出时返回明确错误，而不是把截断的前缀当完整响应。
// 截断的 JSON 会以 "unexpected end of JSON" 报出去，误导排障。
func readCapped(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("response exceeds %d bytes", max)
	}
	return b, nil
}

// StreamLogs 流式读取步骤日志（服务端已脱敏、已校验 checksum）：大日志（最大 500MiB）
// 不经过客户端的内存/上限缓冲。调用方负责 Close。
func (c *Client) StreamLogs(ctx context.Context, id, step string) (io.ReadCloser, error) {
	return c.streamGet(ctx, runPath(id)+"/logs/"+url.PathEscape(step))
}

// StreamArtifact 流式读取归档 tar；第二个返回值是脱敏后 tar 流的摘要（响应头）。
// 一期每份 run 只有一份归档，服务端也只服务 index 1（handlers_runs.go 的 getArtifact），
// 所以这里不暴露序号参数——一个只有合法取值的旗标是假完备。
func (c *Client) StreamArtifact(ctx context.Context, id string) (io.ReadCloser, string, error) {
	req, err := c.newReq(ctx, http.MethodGet, runPath(id)+"/artifacts/1", nil, "", nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		body, rerr := readCapped(resp.Body, 64<<10)
		msg := strings.TrimSpace(string(body))
		if msg == "" && rerr != nil {
			msg = rerr.Error() // 超上限的错误体：至少把原因带出去，别给空消息
		}
		ce := &Error{Status: resp.StatusCode, Code: "http_error", Message: msg}
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &e) == nil && e.Code != "" {
			ce.Code, ce.Message = e.Code, e.Message
		}
		return nil, "", ce
	}
	return resp.Body, resp.Header.Get("X-Archive-SHA256"), nil
}

// streamGet 是流式 GET：4xx/5xx 读有限错误体并返回 *Error，成功时把响应体交给调用方。
func (c *Client) streamGet(ctx context.Context, path string) (io.ReadCloser, error) {
	req, err := c.newReq(ctx, http.MethodGet, path, nil, "", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 400 {
		return resp.Body, nil
	}
	defer resp.Body.Close()
	body, rerr := readCapped(resp.Body, 64<<10)
	msg := strings.TrimSpace(string(body))
	if msg == "" && rerr != nil {
		msg = rerr.Error()
	}
	ce := &Error{Status: resp.StatusCode, Code: "http_error", Message: msg}
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && e.Code != "" {
		ce.Code, ce.Message = e.Code, e.Message
	}
	return nil, ce
}
