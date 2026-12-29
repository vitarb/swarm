# swarm builds as one static binary. cgo is off for the build; the race
# detector (tests only) needs it on.
GO ?= go
# The version a build reports: a rebuilt binary replaces a server left running
# from an older one, and a node follows its server's.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test vet check check-installer
build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/swarm ./cmd/swarm

test:
	CGO_ENABLED=1 $(GO) test -race ./...

vet:
	$(GO) vet ./...
	test -z "$$("$$($(GO) env GOROOT)/bin/gofmt" -l .)"

check-installer: build
	python3 .github/test-installer.py ./bin/swarm

check: vet test check-installer
