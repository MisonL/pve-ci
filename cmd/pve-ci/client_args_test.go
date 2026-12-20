package main

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/client"
	"github.com/MisonL/pve-ci/internal/cliexit"
)

// recordingServer 起一个记录请求次数的测试服务端，返回计数器指针。
func recordingServer(t *testing.T, status int, body string) (string, *int) {
	t.Helper()
	n := 0
	srv := newIPv4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &n
}

// 位置参数被静默忽略：`snapshot upload --project p --file ci.json /tmp/other.json`
// 会丢掉 /tmp/other.json 改传别的文件/空 stdin，用户以为提交了自己的文件。
// 必须像本地 run 一样拒绝位置参数（exit 30），且在发请求之前。
func TestSnapshotUploadRejectsPositionalArgs(t *testing.T) {
	url, n := recordingServer(t, 200, `{"tarSha":"t","contentSha":"c"}`)
	dir := t.TempDir()
	tar := filepath.Join(dir, "src.tar")
	if err := os.WriteFile(tar, []byte("tar-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStderr(t, func() {
		code = runSnapshotUpload([]string{"--project", "p1", "--file", tar, "--server", url, "/tmp/other.tar"})
	})
	if code != cliexit.SchemaInvalid {
		t.Fatalf("exit=%d, want %d (stderr=%s)", code, cliexit.SchemaInvalid, out)
	}
	if *n != 0 {
		t.Fatalf("server must not be called when positional args are present; got %d requests", *n)
	}
}

func TestConfigPublishRejectsPositionalArgs(t *testing.T) {
	url, n := recordingServer(t, 200, `"sha"`)
	dir := t.TempDir()
	ci := filepath.Join(dir, "ci.json")
	if err := os.WriteFile(ci, []byte(`{"schemaVersion":2,"project":"p1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStderr(t, func() {
		code = runConfigPublish([]string{"--project", "p1", "--file", ci, "--server", url, "/tmp/other-ci.json"})
	})
	if code != cliexit.SchemaInvalid {
		t.Fatalf("exit=%d, want %d (stderr=%s)", code, cliexit.SchemaInvalid, out)
	}
	if *n != 0 {
		t.Fatalf("server must not be called when positional args are present; got %d requests", *n)
	}
}

// errors.md 的口径：30 = 参数/配置校验失败（不重试），20 = infra（可重试）。
// 服务端 4xx（缺参、角色错、资源不存在、无权限）重试不会变好 → 30；
// 408/429 与 5xx、网络错误 → 20。
func TestServerErrorExitMapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"400", &client.Error{Status: 400, Code: "bad_request"}, cliexit.SchemaInvalid},
		{"401", &client.Error{Status: 401, Code: "unauthorized"}, cliexit.SchemaInvalid},
		{"403", &client.Error{Status: 403, Code: "forbidden"}, cliexit.SchemaInvalid},
		{"404", &client.Error{Status: 404, Code: "not_found"}, cliexit.SchemaInvalid},
		{"409", &client.Error{Status: 409, Code: "conflict"}, cliexit.SchemaInvalid},
		{"413", &client.Error{Status: 413, Code: "too_large"}, cliexit.SchemaInvalid},
		{"422", &client.Error{Status: 422, Code: "bad_project"}, cliexit.SchemaInvalid},
		{"408", &client.Error{Status: 408, Code: "wait_timeout"}, cliexit.Infra},
		{"429", &client.Error{Status: 429, Code: "rate_limited"}, cliexit.Infra},
		{"500", &client.Error{Status: 500, Code: "internal"}, cliexit.Infra},
		{"503", &client.Error{Status: 503, Code: "not_ready"}, cliexit.Infra},
		{"network", errors.New("dial tcp: connection refused"), cliexit.Infra},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := serverErrorExit(tc.err); got != tc.want {
				t.Fatalf("serverErrorExit(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

// run submit 的必填旗标本地校验：缺 --project/--tar-sha/--config-sha 时
// 此前会发到服务端吃 422，再被折成 20（可重试），agent 会把永久性参数错误反复重投。
func TestRunSubmitValidatesRequiredFlagsLocally(t *testing.T) {
	url, n := recordingServer(t, 201, `{"runId":"r1"}`)
	cases := [][]string{
		{"submit", "--project", "p1"},
		{"submit", "--tar-sha", "t", "--config-sha", "c"},
		{"submit", "--project", "p1", "--tar-sha", "t"},
		{"submit", "--project", "p1", "--config-sha", "c"},
	}
	for _, args := range cases {
		var code int
		out := captureStderr(t, func() {
			code = runRemoteRun(append(args, "--server", url))
		})
		if code != cliexit.SchemaInvalid {
			t.Fatalf("args=%v exit=%d, want %d (stderr=%s)", args, code, cliexit.SchemaInvalid, out)
		}
	}
	if *n != 0 {
		t.Fatalf("server must not be called when required flags are missing; got %d requests", *n)
	}
}

// 服务端 4xx 必须映射到 30：缺 --project 打到 422 此前被折成 20。
func TestRemoteRunMapsServer4xxToSchemaInvalid(t *testing.T) {
	url, _ := recordingServer(t, 422, `{"code":"bad_project","message":"unknown project"}`)
	var code int
	out := captureStderr(t, func() {
		code = runRemoteRun([]string{"list", "--project", "nope", "--server", url})
	})
	if code != cliexit.SchemaInvalid {
		t.Fatalf("exit=%d, want %d (stderr=%s)", code, cliexit.SchemaInvalid, out)
	}
}

// 动词都不认识时不该先去建客户端（未配 server 时报的是 --server required，答非所问）。
func TestTokenUnknownVerbFailsBeforeClientSetup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PVE_CI_SERVER", "")
	t.Setenv("PVE_CI_TOKEN", "")
	var code int
	out := captureStderr(t, func() {
		code = runToken([]string{"foo"})
	})
	if code != cliexit.SchemaInvalid {
		t.Fatalf("exit=%d, want %d (stderr=%s)", code, cliexit.SchemaInvalid, out)
	}
	if !strings.Contains(out, "unknown token subcommand") {
		t.Fatalf("stderr must say unknown subcommand, got: %s", out)
	}
}

// --org 只接受 orgAllowed 里的角色：maintainer 是项目角色，建出来的账号 org 权限全为 false；
// 拼错的角色此前落服务端 4xx 再被折成 20。都要在本地就拒（30）。
func TestUserAddRejectsInvalidOrgRole(t *testing.T) {
	t.Setenv("PVE_CI_STATE_DIR", t.TempDir())
	for _, role := range []string{"maintainer", "superuser", "Admin"} {
		var code int
		out := captureStderr(t, func() {
			code = runUser([]string{"add", "--name", "u", "--org", role, "--offline"})
		})
		if code != cliexit.SchemaInvalid {
			t.Fatalf("role=%q exit=%d, want %d (stderr=%s)", role, code, cliexit.SchemaInvalid, out)
		}
		if !strings.Contains(out, "--org") {
			t.Fatalf("role=%q stderr must point at --org: %s", role, out)
		}
	}
}

func TestProjectCreateRequiresID(t *testing.T) {
	url, n := recordingServer(t, 201, `{"id":"p1"}`)
	var code int
	out := captureStderr(t, func() {
		code = runProject([]string{"create", "--name", "x", "--server", url})
	})
	if code != cliexit.SchemaInvalid {
		t.Fatalf("exit=%d, want %d (stderr=%s)", code, cliexit.SchemaInvalid, out)
	}
	if *n != 0 {
		t.Fatalf("server must not be called without --id; got %d requests", *n)
	}
}

func TestClusterAddRequiresIDAndNode(t *testing.T) {
	url, n := recordingServer(t, 201, `{"id":"c"}`)
	for _, args := range [][]string{
		{"add", "--node", "n1", "--server", url},
		{"add", "--id", "c", "--server", url},
	} {
		var code int
		out := captureStderr(t, func() {
			code = runCluster(args)
		})
		if code != cliexit.SchemaInvalid {
			t.Fatalf("args=%v exit=%d, want %d (stderr=%s)", args, code, cliexit.SchemaInvalid, out)
		}
	}
	if *n != 0 {
		t.Fatalf("server must not be called without --id/--node; got %d requests", *n)
	}
}
