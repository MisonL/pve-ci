.PHONY: build test vet dist check-version

# 发布产物覆盖的平台。CGO_ENABLED=0：SQLite 驱动是 modernc.org/sqlite（纯 Go），
# 交叉编译不需要目标平台工具链，也不会产出一个只能在本机跑的产物。
# 不出 Windows 二进制：internal/lock、internal/source、internal/pipeline 的锁用 POSIX
# syscall.Flock（Windows 无该符号），控制机按 README 前置是 macOS/Linux。真要为 Windows 构建，
# 先把这三处换成跨平台锁并补测试，再把 windows/amd64 加回本列表。
PLATFORMS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64

# VERSION 会进 ldflags、产物文件名和 git tag：只允许 [0-9A-Za-z.+-]。
# Windows checkout 成 CRLF 时这里的字符集会判失败，故 .gitattributes 钉住 VERSION text eol=lf。
check-version:
	@set -eu; \
	version=$$(cat VERSION); \
	case "$$version" in \
		''|*[!0-9A-Za-z.+-]*) \
			echo 'error: VERSION must match ^[0-9A-Za-z.+-]+$$' >&2; \
			exit 1; \
			;; \
	esac

build: check-version
	@set -eu; \
	version=$$(cat VERSION); \
	go build -ldflags "-X github.com/MisonL/pve-ci/internal/version.Version=$$version" -o dist/pve-ci ./cmd/pve-ci

# dist 产出 GitHub Release 的附件：每平台一份自包含二进制，外加 SHA256SUMS。
# 只清自己的产物（dist/pve-ci-<version>-*），不动 make build 的 dist/pve-ci。
dist: check-version
	@set -eu; \
	version=$$(cat VERSION); \
	mkdir -p dist; \
	rm -f -- dist/pve-ci-$$version-* dist/SHA256SUMS; \
	for p in $(PLATFORMS); do \
		goos=$${p%/*}; goarch=$${p#*/}; \
		name=pve-ci-$$version-$$goos-$$goarch; \
		echo "building dist/$$name"; \
		CGO_ENABLED=0 GOOS=$$goos GOARCH=$$goarch \
			go build -trimpath -ldflags "-X github.com/MisonL/pve-ci/internal/version.Version=$$version" \
			-o "dist/$$name" ./cmd/pve-ci; \
	done; \
	cd dist; \
	if command -v sha256sum >/dev/null 2>&1; then \
		sha256sum pve-ci-$$version-* > SHA256SUMS; \
	else \
		shasum -a 256 pve-ci-$$version-* > SHA256SUMS; \
	fi

test:
	go test ./...

vet:
	go vet ./...
