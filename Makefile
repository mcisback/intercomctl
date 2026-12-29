BINARY  := intercomctl
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
DIST    := dist

PREFIX ?= /usr/local
BINDIR ?= $(PREFIX)/bin

LDFLAGS := -s -w -X main.version=$(VERSION)
GOBUILD := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"
SOURCES := $(filter-out %_test.go,$(wildcard *.go)) SKILL.md go.mod go.sum

.PHONY: all build build-all build-macos build-linux build-windows install uninstall test vet clean help

all: build

build: ## Build for this machine into dist/
	$(GOBUILD) -o $(DIST)/$(BINARY) .

build-all: build-macos build-linux build-windows ## Build every platform

build-macos: ## Build for macOS (Intel and Apple silicon)
	GOOS=darwin GOARCH=amd64 $(GOBUILD) -o $(DIST)/$(BINARY)-darwin-amd64 .
	GOOS=darwin GOARCH=arm64 $(GOBUILD) -o $(DIST)/$(BINARY)-darwin-arm64 .

build-linux: ## Build for Linux (amd64 and arm64)
	GOOS=linux GOARCH=amd64 $(GOBUILD) -o $(DIST)/$(BINARY)-linux-amd64 .
	GOOS=linux GOARCH=arm64 $(GOBUILD) -o $(DIST)/$(BINARY)-linux-arm64 .

build-windows: ## Build for Windows (amd64 and arm64)
	GOOS=windows GOARCH=amd64 $(GOBUILD) -o $(DIST)/$(BINARY)-windows-amd64.exe .
	GOOS=windows GOARCH=arm64 $(GOBUILD) -o $(DIST)/$(BINARY)-windows-arm64.exe .

# A file target, so that "sudo make install" after "make" does not need Go.
$(DIST)/$(BINARY): $(SOURCES)
	$(GOBUILD) -o $@ .

install: $(DIST)/$(BINARY) ## Install into $(BINDIR) (macOS and Linux)
	install -d "$(DESTDIR)$(BINDIR)"
	install -m 0755 $(DIST)/$(BINARY) "$(DESTDIR)$(BINDIR)/$(BINARY)"

uninstall: ## Remove the installed binary; ~/.intercom is kept
	rm -f "$(DESTDIR)$(BINDIR)/$(BINARY)"

test: ## Run the tests with the race detector
	go test -race ./...

vet: ## Vet the code for every platform
	GOOS=linux go vet ./...
	GOOS=darwin go vet ./...
	GOOS=windows go vet ./...

clean: ## Remove build output
	rm -rf $(DIST)

help: ## List the targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-14s %s\n", $$1, $$2}'
