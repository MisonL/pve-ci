# Examples

## hello-win

Windows 专属的最小回归目标：一个十几行的 Go 程序，读真实内核版本（`RtlGetVersion`），
按 `-minBuild` 断言版本下限，输出 `hello-win ok: <version> build <n>`。

- `main.go`：程序本身，纯标准库。
- `go.mod`：独立模块，交叉编译 `GOOS=windows GOARCH=amd64`。
- `ci.json`：pve-ci 项目配置（schemaVersion 2）；构建守卫断言产物是 PE32+ 控制台程序，
  guest 步骤断言 stdout 命中 `hello-win ok`。

在 v1 本地流程里：

```sh
make build
dist/pve-ci run --ci-file examples/hello-win/ci.json
```

在 v3 server 流程里（构建发生在 Windows CI，控制机不上传产物）：

```sh
pve-ci project create --id hello-win --name hello-win
pve-ci config publish --project hello-win --file examples/hello-win/ci.json
tar -C examples/hello-win -cf /tmp/src.tar .
pve-ci snapshot upload --project hello-win --file /tmp/src.tar
pve-ci run submit --project hello-win --tar-sha <upload 输出的 tarSha> \
  --config-sha <publish 输出的 sha> --force
pve-ci run wait --run-id <id> --timeout 15m
```

快照 tar 的根目录就是被测项目目录：`windows-ci` 构建后端把 tar 解到
`C:\ci\runs\<runId>\src` 并从 tar 根执行 build 步骤（`build.cwd` 相对它），
不应用 `ci.json` 里的 `repoDir`；`repoDir` 只在 v1 本地流程
（`dist/pve-ci run --ci-file examples/hello-win/ci.json`）里生效。

`ci.json` 里的 `stage.from` 指构建机回传的产物名；server 会把产物放进 ISO 的 stage 区，
guest 侧按 `to` 路径读取。两个字段都在 ci.json 解析时就按构建后端的口径校验（同一个
谓词，见 `internal/prodpath`）：`from` 必须是仓库相对的**文件**路径，段内可以有空格、
`$`、反引号与前导点（`..foo.dll`），但不能有 `%`、`\`、`:`、`| < > ? * "`、控制字符或
尾随点/空格；`to` 只能在 `C:\ci\` 下、且不能含前导或连续空格（`manifest.sha256` 用两个
空格分隔摘要与路径）。写成目录或上述名字会在提交时就被拒（`config_invalid`，不重试），
而不是跑完构建再以 infra 失败收场。
