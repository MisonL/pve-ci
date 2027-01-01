// pve-ci 远程客户端命令：login/user/project/cluster/config/snapshot/token，
// 以及 run submit|wait|logs|events|artifacts|cancel|list|get 子命令。
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MisonL/pve-ci/internal/auth"
	"github.com/MisonL/pve-ci/internal/client"
	"github.com/MisonL/pve-ci/internal/cliexit"
	"github.com/MisonL/pve-ci/internal/lock"
	"github.com/MisonL/pve-ci/internal/paths"
	"github.com/MisonL/pve-ci/internal/store"
	"github.com/MisonL/pve-ci/internal/verdict"
	"github.com/MisonL/pve-ci/internal/version"
	"golang.org/x/term"
)

type sessionFile struct {
	Server string `json:"server"`
	Token  string `json:"token"`
	CSRF   string `json:"csrf"`
	CACert string `json:"cacert,omitempty"`
}

func sessionPath() string { return filepath.Join(paths.ConfigDir(), "client.json") }

// errSessionCorrupt 标记「文件读到了但不是合法 JSON」，与读取失败（权限、EISDIR、I/O）分开：
// `logout --offline` 报原因类别时不能把 I/O 错误说成「内容不可解析」，会把排查带偏。
var errSessionCorrupt = errors.New("corrupt session file")

// loadSessionChecked 读会话文件。文件不存在是正常状态（未登录）；文件损坏要报错，
// 不能当成「没登录过」——那样 401 会把排障方向带到账号权限上。
func loadSessionChecked() (sessionFile, error) {
	var s sessionFile
	b, err := os.ReadFile(sessionPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("%w %s: %v (clear it with `pve-ci logout --offline`, then `pve-ci login`)", errSessionCorrupt, sessionPath(), err)
	}
	return s, nil
}

func saveSession(s sessionFile) error {
	dir := paths.ConfigDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// MkdirAll 不会收紧已存在目录的权限，WriteFile 也不会收紧已存在文件的权限。
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	// 写一半掉电留下截断 JSON，所有命令都会报「未登录」：临时文件 + rename 原子替换。
	tmp, err := os.CreateTemp(dir, ".client.json-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, sessionPath())
}

func newClient(serverFlag, caFlag, patFlag *string) (*client.Client, sessionFile, error) {
	c, sess, _, err := newClientWithConfig(serverFlag, caFlag, patFlag)
	return c, sess, err
}

// newClientWithConfig 同 newClient，但把解析后的 client.Config 一并返回：需要区分
// 「这次用的是本地会话还是 PAT、目标是不是会话所属 server」的调用方（logout）必须看它。
func newClientWithConfig(serverFlag, caFlag, patFlag *string) (*client.Client, sessionFile, client.Config, error) {
	sess, err := loadSessionChecked()
	if err != nil {
		return nil, sess, client.Config{}, err
	}
	cfg, err := clientConfig(sess, *serverFlag, *caFlag, *patFlag)
	if err != nil {
		return nil, sess, client.Config{}, err
	}
	c, err := client.New(cfg)
	return c, sess, cfg, err
}

// normalizeServer 把 server 地址归一到可比较的形态：小写 scheme/host、补默认端口、去尾斜杠。
func normalizeServer(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.TrimRight(strings.ToLower(raw), "/")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	path := strings.TrimRight(u.Path, "/")
	if port != "" {
		return scheme + "://" + host + ":" + port + path
	}
	return scheme + "://" + host + path
}

func sameServer(a, b string) bool { return normalizeServer(a) == normalizeServer(b) }

// clientConfig 组装客户端配置。
//   - PAT（--token 优先，其次 PVE_CI_TOKEN）与 session cookie 互斥：服务端收到两者
//     直接 400 dual_credentials，所以一旦有 PAT 就丢掉会话 token/CSRF。
//   - 会话凭据（cookie/CSRF、登录时记下的 CA）属于登录时的那台 server。本次目标
//     server（--server 或 PVE_CI_SERVER）指向另一台时不能发过去：cookie 会把写权限
//     交给拼错的地址或有合法证书的第三方端点，CA 套错只会把「未登录」报成证书错误。
//     丢的时候在 stderr 说明，免得用户对着一串 401 往账号权限上排查。
func clientConfig(sess sessionFile, server, ca, pat string) (client.Config, error) {
	base := server
	if base == "" {
		base = os.Getenv("PVE_CI_SERVER")
	}
	if base == "" {
		base = sess.Server
	}
	if base == "" {
		return client.Config{}, fmt.Errorf("--server or `pve-ci login` required")
	}
	caExplicit := ca != ""
	if ca == "" {
		// agent/无人值守用 PVE_CI_CACERT 把 CA 固定在环境里，避免每条命令漏 --cacert
		// 只报 x509 unknown authority（看起来像服务端故障）。显式旗标优先。
		if envCA := os.Getenv("PVE_CI_CACERT"); envCA != "" {
			ca, caExplicit = envCA, true
		} else {
			ca = sess.CACert
		}
	}
	bearer := pat
	if bearer == "" {
		bearer = os.Getenv("PVE_CI_TOKEN")
	}
	if bearer != "" {
		sess.Token = ""
		sess.CSRF = ""
	}
	if sess.Server != "" && !sameServer(sess.Server, base) {
		if sess.Token != "" || sess.CSRF != "" {
			eprintf("warning: saved session belongs to %s, not %s; not sending its credentials. Run `pve-ci login --server %s` to sign in.\n", sess.Server, base, base)
		}
		sess.Token = ""
		sess.CSRF = ""
		if !caExplicit {
			ca = ""
		}
	}
	return client.Config{BaseURL: base, CACert: ca, Token: sess.Token, CSRF: sess.CSRF, Bearer: bearer}, nil
}

func randomIdem() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("idem-%d", time.Now().UnixNano())
	}
	return "idem-" + hex.EncodeToString(b)
}

func printJSON(b []byte) int {
	var buf any
	if err := json.Unmarshal(b, &buf); err != nil {
		// 非 JSON 响应体（代理错误页/截断）不是 run 结论：原样打印并退 0 会被当成成功。
		// 只回显前 200 字节（脱敏），完整内容留给服务端日志。
		head := b
		if len(head) > 200 {
			head = head[:200]
		}
		eprintf("response is not JSON: %s\n", head)
		return 20
	}
	out, _ := json.MarshalIndent(buf, "", "  ")
	fmt.Println(string(out))
	return 0
}

func runLogin(args []string) int {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	server := fs.String("server", "", "server base URL (https://host:port)")
	cacert := fs.String("cacert", "", "CA certificate (PEM) for the server")
	name := fs.String("name", "", "account name")
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if *server == "" || *name == "" {
		eprintln("login: --server and --name required")
		return 30
	}
	c, err := client.New(client.Config{BaseURL: *server, CACert: *cacert})
	if err != nil {
		eprintln("login:", err)
		return 30
	}
	pw, err := readPassword("password: ")
	if err != nil {
		eprintln("login:", err)
		return 30
	}
	tok, csrf, err := c.Login(context.Background(), *name, pw)
	if err != nil {
		eprintln("login:", err)
		return serverErrorExit(err)
	}
	if err := saveSession(sessionFile{Server: *server, Token: tok, CSRF: csrf, CACert: *cacert}); err != nil {
		eprintln("login: save session:", err)
		return 30
	}
	fmt.Println("logged in")
	return 0
}

// readPassword 读一行口令：
//   - 交互终端：关掉回显，读一行（输入完按 Enter 即完成，不必等 Ctrl-D）；
//   - 管道/文件：读一行（`printf 'pw\n' | pve-ci ...` 与无换行结尾都支持）。
//
// 此前读到 EOF：交互终端里输入密码按 Enter 后命令会一直等 Ctrl-D，首装建管理员/登录直接卡住。
func readPassword(prompt string) (string, error) {
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		eprint(prompt)
		b, terr := term.ReadPassword(int(os.Stdin.Fd()))
		if terr == nil {
			fmt.Fprintln(os.Stderr)
			return checkPassword(string(b))
		}
		// 终端不支持 termios（部分容器/伪终端）：退回按行读，至少不死等 EOF。
	}
	return readPasswordLine(os.Stdin)
}

// readPasswordLine 读一行（换行或 EOF 结束），去掉行尾换行符。
func readPasswordLine(r io.Reader) (string, error) {
	br := bufio.NewReader(io.LimitReader(r, 4096))
	line, err := br.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return checkPassword(strings.TrimRight(line, "\r\n"))
}

func checkPassword(s string) (string, error) {
	if s == "" {
		return "", fmt.Errorf("empty password")
	}
	return s, nil
}

func runUser(args []string) int {
	if len(args) == 0 {
		eprintln(userUsage)
		return 30
	}
	switch args[0] {
	case "add":
		return runUserAdd(args[1:])
	case "list":
		return runUserList(args[1:])
	case "disable":
		return runUserSetStatus(args[1:], "disable")
	case "enable":
		return runUserSetStatus(args[1:], "enable")
	case "password":
		return runUserPassword(args[1:])
	default:
		eprintf("unknown user subcommand %q\n%s\n", args[0], userUsage)
		return 30
	}
}

const userUsage = "usage: pve-ci user add --name <n> --org <viewer|runner|admin> [--offline | --server <url>]\n" +
	"       pve-ci user list [--server <url>]\n" +
	"       pve-ci user disable|enable --id <user-id> [--server <url>]\n" +
	"       pve-ci user password --id <user-id> [--server <url>]（状态目录用 --state-dir 或 PVE_CI_STATE_DIR）"

func runUserList(args []string) int {
	fs := flag.NewFlagSet("user list", flag.ExitOnError)
	server, pat, cacert := remoteFlags(fs)
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln("user list:", err)
		return 30
	}
	b, err := c.ListUsers(context.Background())
	if err != nil {
		eprintln("user list:", err)
		return serverErrorExit(err)
	}
	return printJSON(b)
}

// runUserSetStatus 停用/启用账号。停用会吊销该账号的会话与 PAT，启用只恢复登录能力。
func runUserSetStatus(args []string, verb string) int {
	fs := flag.NewFlagSet("user "+verb, flag.ExitOnError)
	server, pat, cacert := remoteFlags(fs)
	id := fs.String("id", "", "user id（`pve-ci user list` 可查）")
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if *id == "" {
		eprintf("user %s: --id required\n", verb)
		return 30
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintf("user %s: %v\n", verb, err)
		return 30
	}
	ctx := context.Background()
	var b []byte
	if verb == "disable" {
		b, err = c.DisableUser(ctx, *id)
	} else {
		b, err = c.EnableUser(ctx, *id)
	}
	if err != nil {
		eprintf("user %s: %v\n", verb, err)
		return serverErrorExit(err)
	}
	return printJSON(b)
}

func runUserPassword(args []string) int {
	fs := flag.NewFlagSet("user password", flag.ExitOnError)
	server, pat, cacert := remoteFlags(fs)
	id := fs.String("id", "", "user id（`pve-ci user list` 可查）")
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if *id == "" {
		eprintln("user password: --id required")
		return 30
	}
	pw, err := readPassword("new password: ")
	if err != nil {
		eprintln("user password:", err)
		return 30
	}
	if len(pw) < auth.MinPasswordLen {
		eprintf("user password: 口令至少 %d 个字符\n", auth.MinPasswordLen)
		return 30
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln("user password:", err)
		return 30
	}
	b, err := c.SetUserPassword(context.Background(), *id, pw)
	if err != nil {
		eprintln("user password:", err)
		return serverErrorExit(err)
	}
	return printJSON(b)
}

func runUserAdd(args []string) int {
	fs := flag.NewFlagSet("user add", flag.ExitOnError)
	name := fs.String("name", "", "account name")
	role := fs.String("org", "runner", "org role")
	offline := fs.Bool("offline", false, "write directly to the local state DB (server must be stopped)")
	server := fs.String("server", "", "server base URL")
	pat := patFlag(fs)
	cacert := fs.String("cacert", "", "CA certificate")
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if *name == "" {
		eprintln("user add: --name required")
		return 30
	}
	// --org 只接受组织级角色。maintainer 是项目角色：Auth.CreateUser 以前只看
	// RoleRank != 0 就放行，建出来的账号 org 权限全为 false。
	if !auth.IsOrgRole(*role) {
		eprintf("user add: --org 只接受 viewer|runner|admin（收到 %q）\n", *role)
		return 30
	}
	if len(*name) > auth.MaxUserNameLen {
		eprintf("user add: --name 最长 %d 字节\n", auth.MaxUserNameLen)
		return 30
	}
	pw, err := readPassword("password: ")
	if err != nil {
		eprintln("user add:", err)
		return 30
	}
	if len(pw) < auth.MinPasswordLen {
		eprintf("user add: 口令至少 %d 个字符\n", auth.MinPasswordLen)
		return 30
	}
	if *offline {
		// 状态目录由全局 --state-dir 收口（stripStateDirFlag 设 PVE_CI_STATE_DIR 后摘除参数），
		// 子命令不再自己注册同名旗标：注册了也永远拿不到值，离线建号会直接报"缺 --state-dir"。
		stateDir := paths.StateDir()
		tok, lerr := lock.Acquire(stateDir, lock.LeaseSpec{PID: os.Getpid(), TTL: time.Minute})
		if lerr != nil {
			eprintln("user add --offline: server or another writer holds the lock:", lerr)
			return 22
		}
		defer func() { _ = tok.Release() }()
		st, err := store.Open(filepath.Join(stateDir, "ci.db"), store.Options{})
		if err != nil {
			eprintln(err)
			return 20
		}
		defer func() { _ = st.Close() }()
		a := auth.NewLocal(st, nil)
		id, err := a.CreateUser(context.Background(), *name, pw, *role)
		if err != nil {
			eprintln("user add:", err)
			// 与 HTTP 路径同口径：重名/角色/口令这类永久失败退 30（重试不会变好），
			// 只有真正的存储故障才是可重试的 20。
			if offlineUserAddPermanent(err) {
				return 30
			}
			return 20
		}
		fmt.Println(id)
		return 0
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln("user add:", err)
		return 30
	}
	id, err := c.AdminCreateUser(context.Background(), *name, pw, *role)
	if err != nil {
		eprintln("user add:", err)
		return serverErrorExit(err)
	}
	fmt.Println(id)
	return 0
}

func runProject(args []string) int {
	if len(args) == 0 {
		eprintln("usage: pve-ci project create|list|delete|member list|member add|member remove")
		return 30
	}
	if args[0] == "member" {
		return runProjectMember(args[1:])
	}
	switch args[0] {
	case "list":
		fs := flag.NewFlagSet("project list", flag.ExitOnError)
		server, pat, cacert := remoteFlags(fs)
		fs.Parse(args[1:])
		if rejectPositional(fs) {
			return 30
		}
		c, _, err := newClient(server, cacert, pat)
		if err != nil {
			eprintln(err)
			return 30
		}
		b, err := c.ListProjects(context.Background())
		if err != nil {
			eprintln("project list:", err)
			return serverErrorExit(err)
		}
		return printJSON(b)
	case "create":
		fs := flag.NewFlagSet("project create", flag.ExitOnError)
		id := fs.String("id", "", "project id")
		name := fs.String("name", "", "display name")
		server := fs.String("server", "", "")
		pat := patFlag(fs)
		cacert := fs.String("cacert", "", "")
		fs.Parse(args[1:])
		if rejectPositional(fs) {
			return 30
		}
		if *id == "" {
			eprintln("project create: --id required")
			return 30
		}
		c, _, err := newClient(server, cacert, pat)
		if err != nil {
			eprintln(err)
			return 30
		}
		out, err := c.CreateProject(context.Background(), *id, *name)
		if err != nil {
			eprintln("project create:", err)
			return serverErrorExit(err)
		}
		return printJSON(out)
	case "delete":
		fs := flag.NewFlagSet("project delete", flag.ExitOnError)
		id := fs.String("id", "", "project id")
		yes := fs.Bool("yes", false, "确认执行不可逆删除")
		confirm := fs.String("confirm", "", "逐字重复要删除的项目号")
		dryRun := fs.Bool("dry-run", false, "只打印这次会带走多少行，不删除")
		server := fs.String("server", "", "")
		pat := patFlag(fs)
		cacert := fs.String("cacert", "", "")
		fs.Parse(args[1:])
		if rejectPositional(fs) {
			return 30
		}
		if *id == "" {
			eprintln("project delete: --id required")
			return 30
		}
		// 预览是纯读，走在确认门之前：它不破坏任何东西，而「先看清楚会带走多少行」正是
		// 不可逆动作该有的第一步（reap / vm destroy 同样是预览 → 确认 → 执行）。
		if *dryRun {
			pc, _, perr2 := newClient(server, cacert, pat)
			if perr2 != nil {
				eprintln(perr2)
				return 30
			}
			b, ierr := pc.ProjectImpact(context.Background(), *id)
			if ierr != nil {
				eprintln("project delete:", ierr)
				return serverErrorExit(ierr)
			}
			eprintf("project delete: preview for %s (nothing deleted)\n", *id)
			return printJSON(b)
		}
		// 确认门在任何客户端构造与请求之前：删错项目的代价是整段历史，
		// 不能把「忘了带旗标」变成一次已经发出去的 DELETE。
		if gerr := (projectDeleteGate{ID: *id, Confirm: *confirm, Yes: *yes}).check(); gerr != nil {
			eprintln(gerr)
			return 30
		}
		c, _, err := newClient(server, cacert, pat)
		if err != nil {
			eprintln(err)
			return 30
		}
		if err := c.DeleteProject(context.Background(), *id); err != nil {
			eprintln("project delete:", err)
			return serverErrorExit(err)
		}
		fmt.Println("deleted")
		return 0
	default:
		eprintln("unknown project subcommand", args[0])
		return 30
	}
}

// runProjectMember 管理项目成员。三条路由一直有（server.go:227-229），但只读 UI 与 CLI 都
// 没有入口，加同事进项目只能手工调 API——那违反「不得绕过 CLI」，也没法被审计。
// 旗标按动词分别定义：`list` 上出现 --user/--role 就当未知旗标拒掉，不静默接受拼错的命令行。
func runProjectMember(args []string) int {
	if len(args) == 0 {
		eprintln("usage: pve-ci project member list|add|remove --project <p> [--user <userId>] [--role <r>]")
		return 30
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "list", "add", "remove":
	default:
		eprintln("unknown project member subcommand", verb)
		return 30
	}
	fs := flag.NewFlagSet("project member "+verb, flag.ExitOnError)
	server, pat, cacert := remoteFlags(fs)
	project := fs.String("project", "", "project id")
	var user *string
	var role *string
	if verb != "list" {
		user = fs.String("user", "", "user id (取 `pve-ci user list` 的 id)")
	}
	if verb == "add" {
		role = fs.String("role", "runner", "project role (viewer|runner|maintainer|admin)")
	}
	fs.Parse(rest)
	if rejectPositional(fs) {
		return 30
	}
	if *project == "" {
		eprintln("project member " + verb + ": --project required")
		return 30
	}
	ctx := context.Background()
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln(err)
		return 30
	}
	switch verb {
	case "list":
		b, err := c.ListMembers(ctx, *project)
		if err != nil {
			eprintln("project member list:", err)
			return serverErrorExit(err)
		}
		return printJSON(b)
	case "add":
		if *user == "" {
			eprintln("project member add: --user required（id 用 `pve-ci user list` 取）")
			return 30
		}
		b, err := c.AddMember(ctx, *project, *user, *role)
		if err != nil {
			eprintln("project member add:", err)
			return serverErrorExit(err)
		}
		return printJSON(b)
	default:
		if *user == "" {
			eprintln("project member remove: --user required（id 用 `pve-ci user list` 取）")
			return 30
		}
		if err := c.RemoveMember(ctx, *project, *user); err != nil {
			eprintln("project member remove:", err)
			return serverErrorExit(err)
		}
		fmt.Println("removed")
		return 0
	}
}

func runCluster(args []string) int {
	if len(args) == 0 || args[0] != "add" {
		eprintln("usage: pve-ci cluster add --id <c> --node <n>")
		return 30
	}
	fs := flag.NewFlagSet("cluster add", flag.ExitOnError)
	id := fs.String("id", "", "cluster id")
	node := fs.String("node", "", "PVE node")
	server := fs.String("server", "", "")
	pat := patFlag(fs)
	cacert := fs.String("cacert", "", "")
	fs.Parse(args[1:])
	if rejectPositional(fs) {
		return 30
	}
	if *id == "" || *node == "" {
		eprintln("cluster add: --id and --node required")
		return 30
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln(err)
		return 30
	}
	out, err := c.AddCluster(context.Background(), *id, *node)
	if err != nil {
		eprintln("cluster add:", err)
		return serverErrorExit(err)
	}
	return printJSON(out)
}

func runConfigPublish(args []string) int {
	fs := flag.NewFlagSet("config publish", flag.ExitOnError)
	project := fs.String("project", "", "project id")
	file := fs.String("file", "ci.json", "ci.json path")
	server := fs.String("server", "", "")
	pat := patFlag(fs)
	cacert := fs.String("cacert", "", "")
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if *project == "" {
		eprintln("config publish: --project required")
		return 30
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		eprintln("config publish:", err)
		return 30
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln(err)
		return 30
	}
	sha, err := c.PublishConfig(context.Background(), *project, raw)
	if err != nil {
		eprintln("config publish:", err)
		// 服务端 400 config_rejected 是配置问题，不是基础设施问题：serverErrorExit
		// 按 4xx → 30（errors.md：按 stderr 修配置，不应重试）。
		return serverErrorExit(err)
	}
	sum := sha256.Sum256(raw)
	fmt.Printf("%s (local %s)\n", sha, hex.EncodeToString(sum[:]))
	return 0
}

// config list 是 runner 取 --config-sha 的入口：提交 run 一定要这个值，而发布配置是
// maintainer 的动作，agent 发不了。服务端只在我方可发布配置时才回 ci.json 原文，
// 这里因此通常只看到 sha 与时间——这正是 runner 需要的全部。
func runConfigList(args []string) int {
	fs := flag.NewFlagSet("config list", flag.ExitOnError)
	project := fs.String("project", "", "project id")
	limit := fs.Int("limit", 0, "只看最近 N 条（服务端上限 200）")
	offset := fs.Int("offset", 0, "跳过前 N 条")
	server, pat, cacert := remoteFlags(fs)
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if *project == "" {
		eprintln("config list: --project required")
		return 30
	}
	if *limit < 0 || *offset < 0 {
		eprintln("config list: --limit/--offset 不能为负")
		return 30
	}
	c, _, _, err := newClientWithConfig(server, cacert, pat)
	if err != nil {
		eprintln("config list:", err)
		return 30
	}
	b, err := c.ListConfigs(context.Background(), *project, *limit, *offset)
	if err != nil {
		eprintln("config list:", err)
		return serverErrorExit(err)
	}
	os.Stdout.Write(b)
	if !strings.HasSuffix(string(b), "\n") {
		fmt.Println()
	}
	// 服务端按 created_at DESC 返回，第一条才是当前生效的配置。漏了这句，
	// 拿列表的人有相当概率挑到旧的一条，随后每轮 run 都以 config_invalid 收场。
	eprintln("config list: 按发布时间倒序，第一条即当前生效配置——`run submit --config-sha` 用它")
	return 0
}

func runSnapshotUpload(args []string) int {
	fs := flag.NewFlagSet("snapshot upload", flag.ExitOnError)
	project := fs.String("project", "", "project id")
	file := fs.String("file", "-", "tar path or - for stdin")
	server := fs.String("server", "", "")
	pat := patFlag(fs)
	cacert := fs.String("cacert", "", "")
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if *project == "" {
		eprintln("snapshot upload: --project required")
		return 30
	}
	var r io.Reader = stdinReader
	if *file != "-" {
		f, err := os.Open(*file)
		if err != nil {
			eprintln("snapshot upload:", err)
			return 30
		}
		defer f.Close()
		r = f
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln(err)
		return 30
	}
	ctx := context.Background()
	// 上传前先问服务端上限。文件输入靠 Content-Length 就能被服务端预先拒掉，
	// stdin 没有长度，超限只会表现为半路断开的网络错误——这里都要在本地先给结论。
	lim, lerr := c.MaxSourceBytes(ctx)
	if lerr != nil {
		eprintf("snapshot upload: 未能取到服务端上限（%v），只按服务端返回判断\n", lerr)
	}
	if lim > 0 {
		if *file != "-" {
			if fi, serr := os.Stat(*file); serr == nil && fi.Mode().IsRegular() && fi.Size() > lim {
				eprintf("snapshot upload: %s 有 %d 字节，超过服务端上限 %d 字节；未上传\n", *file, fi.Size(), lim)
				return 30
			}
		} else {
			r = &cappedReader{r: r, allowed: lim + 1}
		}
	}
	tarSHA, contentSHA, err := c.UploadSnapshot(ctx, *project, r)
	if err != nil {
		// stdin 没有长度，超限只能表现为半路断流；这与「文件超限」同为参数问题（30），
		// 不能落进 serverErrorExit 的 infra（20）——那会让人以为是网络抖动去重试。
		if cr, ok := r.(*cappedReader); ok && cr.exceeded {
			eprintf("snapshot upload: 输入流超过服务端上限 %d 字节；未上传\n", lim)
			return cliexit.SchemaInvalid
		}
		eprintln("snapshot upload:", err)
		return serverErrorExit(err)
	}
	fmt.Printf("tarSha=%s contentSha=%s\n", tarSHA, contentSHA)
	return 0
}

// runLogout 吊销服务端会话并清掉本地凭据文件。此前只有客户端方法、没有入口：
// 退出登录只能等 12 小时过期，或手工删 ~/.config/pve-ci/client.json。
// --offline 不走网络：server 不可达（或会话文件损坏）时仍然能清掉本地凭据——
// 退休动词的拒绝提示把 logout 当 v1 逃生门，而在线 logout 在 server 挂掉时必然失败。
func runLogout(args []string) int {
	fs := flag.NewFlagSet("logout", flag.ExitOnError)
	server, pat, cacert := remoteFlags(fs)
	offline := fs.Bool("offline", false, "不联系 server，只清本地会话文件（服务端会话不被吊销）")
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	if *offline {
		patPresent := strings.TrimSpace(*pat) != "" || strings.TrimSpace(os.Getenv("PVE_CI_TOKEN")) != ""
		return logoutOffline(*server, patPresent)
	}
	c, sess, cfg, err := newClientWithConfig(server, cacert, pat)
	if err != nil {
		eprintln("logout:", err)
		return 30
	}
	if cfg.Bearer != "" {
		// 这次是 API token：服务端的 logout 只吊销 cookie 会话（会回 400 no_session），
		// 而吊销 token 本身是 `token revoke` 的事。两件事不混成一次必然失败的请求，
		// 本地会话文件也不属于本次凭据，原样保留。
		eprintf("logout: 本次用 API token，服务端没有会话可注销；保留 %s 不动，吊销 token 请用 pve-ci token revoke\n", sessionPath())
		return 0
	}
	if err := c.Logout(context.Background()); err != nil {
		var ce *client.Error
		gone := errors.As(err, &ce) && (ce.Status == http.StatusUnauthorized || ce.Status == http.StatusNotFound)
		if !gone {
			eprintln("logout:", err)
			return serverErrorExit(err)
		}
		// 会话早就过期/被吊销：本地那份也是死凭据，说清楚再清掉。
		eprintln("logout: 服务端会话已失效，只清理本地凭据")
	}
	// 本地会话文件属于登录时的那台 server。本次目标是别的 server，或这次是用 PAT
	// 注销（没发送会话凭据）时不能删：删了等于把另一台/另一次登录的凭据弄丢，
	// 而那份会话并没有被吊销。
	switch {
	case sess.Token == "":
		// 本来就没有本地会话。
	case cfg.Bearer != "":
		eprintf("logout: 本次用 API token 注销，未使用本地会话；保留 %s 不动\n", sessionPath())
	case sess.Server == "" || !sameServer(sess.Server, cfg.BaseURL):
		eprintf("logout: 本次目标是 %s，本地会话属于 %s（未吊销）；保留本地会话\n", cfg.BaseURL, sess.Server)
	default:
		if rerr := os.Remove(sessionPath()); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			eprintln("logout: remove session file:", rerr)
			return 30
		}
	}
	fmt.Println("logged out")
	return 0
}

// logoutOffline 是 logout 的不联网分支：只处置本地会话文件，绝不发请求。
// 存在的理由是在线路径的两个死角：server 不可达时 `logout` 必然失败（且按设计保留本地
// 会话，不丢未吊销的凭据），而会话文件损坏时 `loadSessionChecked` 直接报错——可这两种
// 情况下人都需要把这台机器从「已接入 server」翻回 v1 单机模式。
//
// 消息里不回显两个地址做比较：stderr 过全局脱敏，IP 形式的控制器地址会被统一成
// `[REDACTED-IP]:端口`，把「本次目标」和「会话所属」并排打出来只会读成两台一样的机器。
func logoutOffline(serverFlag string, patPresent bool) int {
	target := strings.TrimSpace(serverFlag)
	if target == "" {
		target = strings.TrimSpace(os.Getenv("PVE_CI_SERVER"))
	}
	envPinned := strings.TrimSpace(os.Getenv("PVE_CI_SERVER")) != ""
	// 所有 exit-0 分支共用的收尾：环境变量本身也是「这台机器接入过 server」的信号
	// （clientSessionPresent 看它），清了文件不会解除它；PAT 不归 --offline 管。
	tail := func() {
		if envPinned {
			eprintln("logout --offline: 注意：环境里仍设了 PVE_CI_SERVER，退休动词会继续按 server 部署判定；确实要走 v1 请 unset PVE_CI_SERVER")
		}
		if patPresent {
			eprintln("logout --offline: 不触碰 PAT：PVE_CI_TOKEN/--token 的 PAT 不受影响，吊销 PAT 用 `pve-ci token revoke`")
		}
	}
	// `pve-ci passwd` 在鉴权门之后：会话文件已删（或不可用）而手里也没有 PAT 时，得先 login。
	const containment = "要立刻作废（server 恢复可达后）：本人先 `pve-ci login`（或持 PAT）再 `pve-ci passwd`（需当前口令），或管理员 `pve-ci user password` / `pve-ci user disable`（不能停用自己）——改口令与停用都会清掉该账号全部会话并吊销其 PAT"
	sess, err := loadSessionChecked()
	if err != nil {
		// 读不出也解析不了：这份凭据已经不可用了（每个读会话的命令都会在同一步失败），
		// 清掉它就是 --offline 的职责。但归属无从确认，消息必须说「不知道属于哪台」，
		// 不能假装知道。只报原因类别不报原始错误：原始错误里带着「用 logout --offline
		// 清掉它」的提示，由本命令自己打出来是自指。
		if rerr := os.Remove(sessionPath()); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			eprintln("logout --offline: remove session file:", rerr)
			return 30
		}
		reason := "读取失败"
		switch {
		case errors.Is(err, os.ErrPermission):
			reason = "不可读取（权限）"
		case errors.Is(err, errSessionCorrupt):
			reason = "内容不可解析"
		}
		eprintf("logout --offline: 本地会话文件 client.json %s\n", reason)
		eprintln("logout --offline: 无法确认它属于哪台 server；已删除本地文件，服务端会话未吊销（若它还存在）")
		eprintln("logout --offline: " + containment)
		tail()
		return 0
	}
	switch {
	case sess.Server == "" && sess.Token == "":
		eprintln("logout --offline: 本地没有保存的会话（client.json 不存在或为空），无需清理")
		tail()
		return 0
	case target != "" && sess.Server == "":
		// 文件里有 token 却没写 server：归属未知，不能断定它属于本次目标，也不宣称是「另一台」。
		eprintln("logout --offline: 本地会话文件里没有 server 字段，无法确认归属；未做任何删除，本地凭据原样保留")
		tail()
		return 0
	case target != "" && !sameServer(sess.Server, target):
		// 与在线路径同判据：别的 server 的凭据不属于本次操作，删了只会让那份会话变成
		// 「还活着但没人拿得到」。
		eprintln("logout --offline: 本次目标与本地会话所属的 server 不是同一台；未吊销任何会话，本地凭据原样保留")
		tail()
		return 0
	}
	if rerr := os.Remove(sessionPath()); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		eprintln("logout --offline: remove session file:", rerr)
		return 30
	}
	if sess.Server != "" {
		eprintf("logout --offline: 已删除本地会话凭据 client.json（属于 %s）\n", sess.Server)
	} else {
		eprintln("logout --offline: 已删除本地会话凭据 client.json（文件里没有 server 字段，归属未知）")
	}
	eprintln("logout --offline: 未吊销服务端会话（若它还存在；会话会在自身 TTL 后过期）")
	eprintln("logout --offline: " + containment)
	tail()
	return 0
}

func runClusters(args []string) int {
	fs := flag.NewFlagSet("clusters", flag.ExitOnError)
	server, pat, cacert := remoteFlags(fs)
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln("clusters:", err)
		return 30
	}
	b, err := c.Clusters(context.Background())
	if err != nil {
		eprintln("clusters:", err)
		return serverErrorExit(err)
	}
	return printJSON(b)
}

func runCapacity(args []string) int {
	fs := flag.NewFlagSet("capacity", flag.ExitOnError)
	server, pat, cacert := remoteFlags(fs)
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln("capacity:", err)
		return 30
	}
	b, err := c.Capacity(context.Background())
	if err != nil {
		eprintln("capacity:", err)
		return serverErrorExit(err)
	}
	return printJSON(b)
}

// runReapRemote 走 server 的回收接口（v3 里唯一有 VM 归属视图的一方）。
// 破坏性执行的门禁与本地路径同口径：交互终端 + scheduler 角色才允许 --execute --yes。
func runReapRemote(server, cacert, pat string, execute, yes, dryRun bool) int {
	if execute && yes && !dryRun {
		gate := reapExecutionGate{Interactive: reapInteractive(), Role: os.Getenv(reapSchedulerRoleEnv)}
		if gerr := gate.check(); gerr != nil {
			eprintf("reap: %v\n", gerr)
			return cliexit.Infra
		}
	}
	c, _, err := newClient(&server, &cacert, &pat)
	if err != nil {
		eprintln("reap:", err)
		return 30
	}
	eprintln("reap: server 模式（POST /v1/admin/reap）")
	b, err := c.Reap(context.Background(), execute && yes && !dryRun)
	if err != nil {
		eprintln("reap:", err)
		return serverErrorExit(err)
	}
	return printJSON(b)
}

func runRemoteRun(args []string) int {
	if len(args) == 0 {
		eprintf("usage: pve-ci run %s\n", strings.Join(remoteRunVerbs, "|"))
		return 30
	}
	verb, rest := args[0], args[1:]
	fs := flag.NewFlagSet("run "+verb, flag.ExitOnError)
	server := fs.String("server", "", "")
	pat := patFlag(fs)
	cacert := fs.String("cacert", "", "")
	runID := fs.String("run-id", "", "run id")
	project := fs.String("project", "", "project id")
	tarSHA := fs.String("tar-sha", "", "snapshot tar sha")
	configSHA := fs.String("config-sha", "", "ci config sha")
	force := fs.Bool("force", false, "bypass result cache")
	keepOnFailure := fs.Bool("keep-on-failure", false, "保留失败虚拟机（需用户明确同意）")
	noDestroy := fs.Bool("no-destroy", false, "保留虚拟机（需用户明确同意）")
	coalesce := fs.Bool("coalesce", true, "合并重复 run；使用 --coalesce=false 关闭")
	idem := fs.String("idempotency-key", "", "idempotency key (default random)")
	step := fs.String("step", "", "step id for logs")
	outFile := fs.String("out", "-", "artifact output path")
	limit := fs.Int("limit", 0, "run list: 只看最近 N 条（服务端上限 200）")
	offset := fs.Int("offset", 0, "run list: 跳过前 N 条（配合 --limit 翻页；排序按创建时间倒序 + 入库序）")
	priority := fs.Int("priority", 0, "run submit: 排队优先级 0-10（默认 0；服务端按 eff = priority + 已排队小时数 取队首，上限 10）")
	timeout := fs.Duration("timeout", defaultWaitTimeout, "总超时：客户端在此时长内轮询 /wait，服务端单次最多等待 2 分钟")
	fs.Bool("json", false, "输出 JSON（logs/artifacts 是流式字节，不适用）")
	fs.Parse(rest)
	if rejectPositional(fs) {
		return 30
	}
	// 动词自己的旗标白名单：拼到别的动词上的旗标必须报错，不能静默接受。
	if rejectFlagsNotForVerb(fs, verb) {
		return 30
	}
	// 流式动词没有 JSON 形态：--json 明确拒绝，而不是收下旗标什么也不做。
	if flagWasSet(fs, "json") && (verb == "logs" || verb == "artifacts") {
		eprintf("run %s: 输出是流式字节，没有 JSON 形态（--json 不适用）\n", verb)
		return 30
	}
	if verb == "submit" && (*project == "" || *tarSHA == "" || *configSHA == "") {
		eprintln("run submit: --project, --tar-sha and --config-sha required")
		return 30
	}
	// 越界在本地就拒：服务端 eff 封顶 10，填 100 并不会更靠前，静默收下只会让人误以为
	// 自己拿到了最高优先级（省一次往返，也把范围写在错误消息里）。
	if verb == "submit" && flagWasSet(fs, "priority") && (*priority < 0 || *priority > 10) {
		eprintf("run submit: --priority 必须在 0-10（服务端 eff = priority + 已排队小时数，上限 10），收到 %d\n", *priority)
		return 30
	}
	if verb == "logs" && *step == "" {
		eprintln("run logs: 需要 --step <id>；step id 可从 run get 的 verdict.steps 或 run events 查看")
		return 30
	}
	if verb == "list" && *project == "" {
		eprintln("run list: 需要 --project <project>（服务端按项目列 run）")
		return 30
	}
	if flagWasSet(fs, "offset") && *offset < 0 {
		eprintln("run list: --offset 不能为负")
		return 30
	}
	if verb == "get" && *runID == "" {
		eprintln("run get: 需要 --run-id <id>")
		return 30
	}
	if verb == "wait" && *timeout <= 0 {
		// 此前 <=0 被静默改成 30s：写 --timeout 0（以为不限时）实际只等半分钟。
		eprintln("run wait: --timeout 必须大于 0")
		return 30
	}
	if *runID == "" {
		switch verb {
		case "wait", "logs", "events", "artifacts", "cancel":
			eprintf("run %s: 需要 --run-id <id>\n", verb)
			return 30
		}
	}

	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln(err)
		return 30
	}
	ctx := context.Background()
	switch verb {
	case "submit":
		key := *idem
		if key == "" {
			key = randomIdem()
		}
		ref, err := c.SubmitRun(ctx, *project, *tarSHA, *configSHA,
			remoteSubmitFlags(*force, *keepOnFailure, *noDestroy, *coalesce), key, *priority)
		if err != nil {
			eprintln("run submit:", err)
			return serverErrorExit(err)
		}
		b, _ := json.Marshal(ref)
		return printJSON(b)
	case "list":
		b, err := c.ListRunsPage(ctx, *project, *limit, *offset)
		if err != nil {
			eprintln("run list:", err)
			return serverErrorExit(err)
		}
		return printJSON(b)
	case "get":
		b, err := c.GetRun(ctx, *runID)
		if err != nil {
			eprintln("run get:", err)
			return serverErrorExit(err)
		}
		return printJSON(b)
	case "wait":
		b, err := c.WaitRun(ctx, *runID, *timeout)
		if err != nil {
			eprintln("run wait:", err)
			return serverErrorExit(err)
		}
		code := waitExitCode(b)
		printJSON(b)
		return code
	case "logs":
		// 流式输出：单份步骤日志可达 500MiB，整份读进内存会 OOM 且被 64MiB 上限拒绝。
		rc, err := c.StreamLogs(ctx, *runID, *step)
		if err != nil {
			eprintln("run logs:", err)
			return serverErrorExit(err)
		}
		defer rc.Close()
		if _, cerr := io.Copy(os.Stdout, rc); cerr != nil {
			eprintln("run logs: stream:", cerr)
			return 20
		}
		return 0
	case "events":
		b, err := c.Events(ctx, *runID)
		if err != nil {
			eprintln("run events:", err)
			return serverErrorExit(err)
		}
		return printJSON(b)
	case "artifacts":
		// 流式落盘：与大日志同理，归档 tar 可能远大于内存上限。
		rc, sha, err := c.StreamArtifact(ctx, *runID)
		if err != nil {
			eprintln("run artifacts:", err)
			return serverErrorExit(err)
		}
		defer rc.Close()
		h := sha256.New()
		var f *os.File
		tmpPath := ""
		var dst io.Writer = h
		if *outFile == "-" {
			dst = io.MultiWriter(os.Stdout, h)
		} else {
			// 先写同目录临时文件、校验通过再 rename：失败不破坏已存在的 --out 目标文件。
			f, err = os.CreateTemp(filepath.Dir(*outFile), filepath.Base(*outFile)+".part-*")
			if err != nil {
				eprintln("run artifacts:", err)
				return 30
			}
			tmpPath = f.Name()
			dst = io.MultiWriter(f, h)
		}
		_, cerr := io.Copy(dst, rc)
		if f != nil {
			if ferr := f.Close(); cerr == nil {
				cerr = ferr
			}
		}
		if cerr != nil {
			if tmpPath != "" {
				_ = os.Remove(tmpPath)
			}
			eprintln("run artifacts: stream:", cerr)
			return 20
		}
		// 下载内容必须与响应头的 X-Archive-SHA256 一致：中断/代理改写都要在这里现形。
		if sha != "" {
			got := hex.EncodeToString(h.Sum(nil))
			if got != sha {
				if tmpPath != "" {
					_ = os.Remove(tmpPath)
				}
				eprintf("run artifacts: sha mismatch (got %s, want %s)\n", got, sha)
				return 20
			}
		}
		if tmpPath != "" {
			if cerr := os.Chmod(tmpPath, 0o600); cerr != nil {
				_ = os.Remove(tmpPath)
				eprintln("run artifacts:", cerr)
				return 20
			}
			if cerr := os.Rename(tmpPath, *outFile); cerr != nil {
				_ = os.Remove(tmpPath)
				eprintln("run artifacts:", cerr)
				return 20
			}
		}
		if sha == "" {
			// 没有摘要就没有做完整性校验：打印 "(sha )" 会让脚本以为校验通过。
			eprintf("archive %s: 服务端未提供 X-Archive-SHA256，未做完整性校验\n", *outFile)
			return 0
		}
		eprintf("archive %s (sha %s)\n", *outFile, sha)
		return 0
	case "cancel":
		b, err := c.Cancel(ctx, *runID)
		if err != nil {
			eprintln("run cancel:", err)
			return serverErrorExit(err)
		}
		return printJSON(b)
	default:
		eprintln("unknown run subcommand", verb)
		return 30
	}
}

// remoteRunFlags 是每个 run 远程动词真正接受的旗标。所有旗标注册在同一个 FlagSet 上
// （共用解析），但设置了本动词不认识的旗标必须报错退出：`run cancel --no-destroy`
// 以前被静默接受，用户会以为失败现场被保留了。
var remoteRunFlags = map[string][]string{
	"submit":    {"server", "token", "cacert", "project", "tar-sha", "config-sha", "force", "keep-on-failure", "no-destroy", "coalesce", "idempotency-key", "priority", "json"},
	"list":      {"server", "token", "cacert", "project", "limit", "offset", "json"},
	"get":       {"server", "token", "cacert", "run-id", "json"},
	"wait":      {"server", "token", "cacert", "run-id", "timeout", "json"},
	"logs":      {"server", "token", "cacert", "run-id", "step", "json"},
	"events":    {"server", "token", "cacert", "run-id", "json"},
	"artifacts": {"server", "token", "cacert", "run-id", "out", "json"},
	"cancel":    {"server", "token", "cacert", "run-id", "json"},
}

// flagWasSet 报告旗标是否被显式设置过（与默认值区分）。
func flagWasSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func rejectFlagsNotForVerb(fs *flag.FlagSet, verb string) bool {
	allowed := map[string]bool{}
	for _, n := range remoteRunFlags[verb] {
		allowed[n] = true
	}
	var bad []string
	fs.Visit(func(f *flag.Flag) {
		if !allowed[f.Name] {
			bad = append(bad, "--"+f.Name)
		}
	})
	if len(bad) == 0 {
		return false
	}
	eprintf("run %s: 不支持 %s（本动词可用: %s）\n", verb, strings.Join(bad, " "), strings.Join(remoteRunFlags[verb], " "))
	return true
}

// stdinReader 是 `--file -` 的输入源；测试替换它来模拟无长度流。
var stdinReader io.Reader = os.Stdin

var errSnapshotTooLarge = errors.New("snapshot exceeds the server upload limit")

// cappedReader 给没有长度的上传流计数：读满 allowed 字节后直接报错停下，
// 让调用方看到「超过服务端上限」而不是连接错误。
type cappedReader struct {
	r        io.Reader
	allowed  int64
	exceeded bool
}

func (cr *cappedReader) Read(p []byte) (int, error) {
	if cr.allowed <= 0 {
		cr.exceeded = true
		return 0, errSnapshotTooLarge
	}
	if int64(len(p)) > cr.allowed {
		p = p[:cr.allowed]
	}
	n, err := cr.r.Read(p)
	cr.allowed -= int64(n)
	return n, err
}

const defaultWaitTimeout = 15 * time.Minute

func remoteSubmitFlags(force, keepOnFailure, noDestroy, coalesce bool) map[string]any {
	flags := map[string]any{"force": force}
	if keepOnFailure {
		flags["keepOnFailure"] = true
	}
	if noDestroy {
		flags["noDestroy"] = true
	}
	if !coalesce {
		flags["coalesce"] = false
	}
	return flags
}

func runToken(args []string) int {
	if len(args) == 0 {
		eprintln("usage: pve-ci token create --project <p> [--out <file>] | revoke --project <p> --id <t> | list --project <p> | list --all")
		return 30
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "create", "revoke", "list":
	default:
		// 动词先判：否则未配 server 时报的是「--server required」，答非所问。
		eprintf("unknown token subcommand %q（可用: create|revoke|list）\n", verb)
		return 30
	}
	fs := flag.NewFlagSet("token "+verb, flag.ExitOnError)
	project := fs.String("project", "", "project id")
	role := fs.String("role", "runner", "token role")
	id := fs.String("id", "", "token id (revoke)")
	out := fs.String("out", "", "token create: 把明文写进该文件（0600），stdout 只留 id")
	all := fs.Bool("all", false, "token list: 清点全组织的 PAT（需 org 管理员，忽略 --project）")
	server := fs.String("server", "", "")
	pat := patFlag(fs)
	cacert := fs.String("cacert", "", "")
	fs.Parse(rest)
	if rejectPositional(fs) {
		return 30
	}
	switch verb {
	case "create":
		if *project == "" {
			eprintln("token create: --project required")
			return 30
		}
	case "revoke":
		if *project == "" || *id == "" {
			eprintln("token revoke: --project and --id required")
			return 30
		}
	case "list":
		if *project == "" && !*all {
			eprintln("token list: --project required（或 --all：org 管理员清点全组织 PAT）")
			return 30
		}
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln(err)
		return 30
	}
	ctx := context.Background()
	switch verb {
	case "create":
		tid, plain, err := c.CreateToken(ctx, *project, *role)
		if err != nil {
			eprintln("token create:", err)
			return serverErrorExit(err)
		}
		if *out != "" {
			// 明文进文件（0600）而不是 stdout：贴进终端记录、工单或 agent transcript 的
			// 事故就是这么发生的。文件已存在时不覆盖——覆盖会悄悄丢掉上一枚凭据的副本。
			if _, serr := os.Stat(*out); serr == nil {
				eprintf("token create: %s 已存在，不覆盖（换一个路径或先移走）\n", *out)
				return 30
			}
			f, ferr := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if ferr != nil {
				eprintln("token create:", ferr)
				return 20
			}
			_, werr := fmt.Fprintf(f, "PVE_CI_TOKEN=%s\n", plain)
			if werr != nil {
				f.Close()
				eprintln("token create: write:", werr)
				return 20
			}
			if cerr := f.Close(); cerr != nil {
				eprintln("token create: close:", cerr)
				return 20
			}
			eprintf("token create: 明文已写入 %s（0600）；id=%s，作用域 project=%s role=%s\n", *out, tid, *project, *role)
			fmt.Printf("id=%s\n", tid)
			return 0
		}
		fmt.Printf("id=%s token=%s\n", tid, plain)
		eprintln("token create: 明文只出现这一次。别贴进日志/工单/agent 输出——用 --out <文件> 直接落 0600")
		return 0
	case "revoke":
		if err := c.RevokeToken(ctx, *project, *id); err != nil {
			eprintln("token revoke:", err)
			return serverErrorExit(err)
		}
		fmt.Println("revoked")
		return 0
	case "list":
		var b []byte
		var err error
		if *all {
			b, err = c.AdminTokens(ctx)
		} else {
			b, err = c.ListTokens(ctx, *project)
		}
		if err != nil {
			eprintln("token list:", err)
			return serverErrorExit(err)
		}
		return printJSON(b)
	default:
		eprintln("unknown token subcommand", verb)
		return 30
	}
}

// remoteFlags 注册远程动词共用的三个旗标，返回顺序是 (server, pat, cacert)。
func remoteFlags(fs *flag.FlagSet) (server, pat, cacert *string) {
	server = fs.String("server", "", "server base URL (default: $PVE_CI_SERVER or the saved session)")
	pat = patFlag(fs)
	cacert = fs.String("cacert", "", "CA certificate (PEM)")
	return server, pat, cacert
}

// patFlag 注册 --token；旗标默认值必须留空。
// Go 的 flag 包会把默认值写进 usage 文本，默认值取自环境变量的话，
// 任何 `--help` 或旗标拼错都会把 PAT 打进终端记录与 CI 日志。
// 环境回落（PVE_CI_TOKEN）放在 clientConfig 里做。
func patFlag(fs *flag.FlagSet) *string {
	return fs.String("token", "", "admin PAT (default: $PVE_CI_TOKEN)")
}

// waitExitCode 把 wait 返回的 runSummary 终态映射为进程退出码；
// 解析失败或非 done 一律失败关闭为 infra。
// cancelled 在这里按服务端语义返回 20（取消请求）：本地 run 收到 SIGINT 才是 130，
// 两者差别见 skill references/errors.md。
func waitExitCode(b []byte) int {
	var sum struct {
		State   string `json:"state"`
		Verdict *struct {
			Status       string  `json:"status"`
			FailureClass *string `json:"failureClass"`
		} `json:"verdict"`
	}
	if err := json.Unmarshal(b, &sum); err != nil {
		return cliexit.Infra
	}
	if sum.State != "done" || sum.Verdict == nil {
		return cliexit.Infra
	}
	return cliexit.Code(verdict.Verdict{Status: sum.Verdict.Status, FailureClass: sum.Verdict.FailureClass})
}

// remoteRunVerbs 是 run 的远程子命令白名单：唯一事实来源。
// main.go 只在命中时进 runRemoteRun，未命中的落到本地 run；
// 白名单漏一个子命令（如 events）会被本地 run 当位置参数吞掉、真开跑一轮。
// 分发 switch（runRemoteRun 里的 switch verb）必须覆盖同一组，
// 由 run_dispatch_test.go 扫描源码守住两边不漂移。
var remoteRunVerbs = []string{"submit", "wait", "logs", "events", "artifacts", "cancel", "list", "get"}

func remoteRunVerb(v string) bool {
	for _, known := range remoteRunVerbs {
		if v == known {
			return true
		}
	}
	return false
}

// offlineUserAddPermanent 判定 `user add --offline` 的失败是否是输入类（永久失败）：
// 这类错误重试只会一样失败，不能按 infra（20）报给调度器。
func offlineUserAddPermanent(err error) bool {
	return errors.Is(err, auth.ErrForbidden) || errors.Is(err, auth.ErrBadUserName) ||
		errors.Is(err, auth.ErrWeakPassword) || errors.Is(err, store.ErrDuplicateUser)
}

// runWhoami 打印当前凭据的身份与 PAT 作用域。审计只按 actor 记账、不含 token id，
// 所以共用凭据的 agent 需要能自己问出「我是谁、这枚令牌 scoped 到哪个项目」。
func runWhoami(args []string) int {
	fs := flag.NewFlagSet("whoami", flag.ExitOnError)
	server, pat, cacert := remoteFlags(fs)
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln("whoami:", err)
		return 30
	}
	b, err := c.WhoAmI(context.Background())
	if err != nil {
		eprintln("whoami:", err)
		return serverErrorExit(err)
	}
	return printJSON(b)
}

// runServerInfo 打印 server 的版本、契约号与 degraded 状态（GET /readyz，无需凭据）。
// 契约号不一致时只在 stderr 告警、不改退出码：让 agent 知道「服务端比你手里的 CLI 新/旧」
// 是有用的现场信息，但不是这次查询的失败。
func runServerInfo(args []string) int {
	fs := flag.NewFlagSet("info", flag.ExitOnError)
	server, pat, cacert := remoteFlags(fs)
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	c, _, cfg, err := newClientWithConfig(server, cacert, pat)
	if err != nil {
		eprintln("info:", err)
		return 30
	}
	b, err := c.ServerInfo(context.Background())
	if err != nil {
		eprintln("info:", err)
		return serverErrorExit(err)
	}
	var meta struct {
		Contract string `json:"contract"`
		Version  string `json:"version"`
	}
	if json.Unmarshal(b, &meta) == nil && meta.Contract != "" && meta.Contract != version.ContractVersion {
		eprintf("warning: server %s 的契约号 %s 与本地 CLI %s 不一致（%s）；先 `pve-ci skill check`，再按 docs/operations.md 对齐版本\n",
			cfg.BaseURL, meta.Contract, version.ContractVersion, meta.Version)
	}
	return printJSON(b)
}

// readTwoPasswords 读「当前口令 + 新口令」。不能复用两次 readPassword：那条路径每次都
// 新建 bufio.Reader，第一次读会把后面的行连缓冲一起吞掉（非 TTY 下第二行直接丢）。
func readTwoPasswords() (string, string, error) {
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		eprint("current password: ")
		cur, cerr := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if cerr != nil {
			return "", "", cerr
		}
		eprint("new password: ")
		nw, nerr := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if nerr != nil {
			return "", "", nerr
		}
		return string(cur), string(nw), nil
	}
	br := bufio.NewReader(io.LimitReader(os.Stdin, 8192))
	read := func(what string) (string, error) {
		line, err := br.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		s := strings.TrimRight(line, "\r\n")
		if s == "" {
			return "", fmt.Errorf("empty %s", what)
		}
		return s, nil
	}
	cur, err := read("current password")
	if err != nil {
		return "", "", err
	}
	nw, err := read("new password")
	if err != nil {
		return "", "", err
	}
	return cur, nw, nil
}

// runPasswd 自助轮换自己的口令。口令只从 stdin/终端读，不进 argv（`ps` 能看到命令行）。
// 成功后当前会话与该账号的全部 PAT 立即失效，所以要提示重新登录/重发 PAT。
func runPasswd(args []string) int {
	fs := flag.NewFlagSet("passwd", flag.ExitOnError)
	server, pat, cacert := remoteFlags(fs)
	fs.Parse(args)
	if rejectPositional(fs) {
		return 30
	}
	cur, nw, err := readTwoPasswords()
	if err != nil {
		eprintln("passwd:", err)
		return 30
	}
	if len(nw) < auth.MinPasswordLen {
		eprintf("passwd: 新口令至少 %d 个字符\n", auth.MinPasswordLen)
		return 30
	}
	c, _, err := newClient(server, cacert, pat)
	if err != nil {
		eprintln("passwd:", err)
		return 30
	}
	b, err := c.ChangeOwnPassword(context.Background(), cur, nw)
	if err != nil {
		eprintln("passwd:", err)
		return serverErrorExit(err)
	}
	fmt.Print(string(b))
	eprintln("passwd: 旧会话与旧 PAT 已吊销，请重新 `pve-ci login`，agent 侧要重发 PAT")
	return 0
}
