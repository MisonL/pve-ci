.PHONY: build test vet

build:
	@set -eu; \
	version=$$(cat VERSION); \
	case "$$version" in \
		''|*[!0-9A-Za-z.+-]*) \
			echo 'error: VERSION must match ^[0-9A-Za-z.+-]+$$' >&2; \
			exit 1; \
			;; \
	esac; \
	go build -ldflags "-X github.com/MisonL/pve-ci/internal/version.Version=$$version" -o dist/pve-ci ./cmd/pve-ci

test:
	go test ./...

vet:
	go vet ./...
