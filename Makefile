VERSION := $(shell cat VERSION)
LDFLAGS := -ldflags "-X example.local/pve-ci/internal/version.Version=$(VERSION)"

.PHONY: build test vet

build:
	go build $(LDFLAGS) -o dist/pve-ci ./cmd/pve-ci

test:
	go test ./...

vet:
	go vet ./...
