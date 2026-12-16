VERSION := $(shell cat VERSION)
LDFLAGS := -ldflags "-X github.com/MisonL/pve-ci/internal/version.Version=$(VERSION)"

.PHONY: build test vet

build:
	go build $(LDFLAGS) -o dist/pve-ci ./cmd/pve-ci

test:
	go test ./...

vet:
	go vet ./...
