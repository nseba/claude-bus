BINARY   := claude-bus
PKG      := ./cmd/claude-bus
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS  := -s -w -X main.version=$(VERSION)
GOFLAGS  := -trimpath
DIST     := dist
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64

PREFIX      ?= $(HOME)/.local
SHARE_DIR   ?= $(HOME)/.local/share/claude-bus
DATA_DIR    ?= $(HOME)/Library/Application Support/claude-bus
AGENT_PLIST := $(HOME)/Library/LaunchAgents/com.claude-bus.plist
LOG_DIR     := $(HOME)/Library/Logs/claude-bus
UID         := $(shell id -u)

.PHONY: all build test test-short lint cross install-macos uninstall-macos restart-macos share clean

all: build

build:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o bin/$(BINARY) $(PKG)

test:
	go test -race -count=1 ./...

test-short:
	go test -count=1 ./internal/...

lint:
	go vet ./...
	@if command -v golangci-lint >/dev/null 2>&1; then golangci-lint run ./...; else echo "golangci-lint not installed; ran go vet only"; fi
	@if command -v shellcheck >/dev/null 2>&1; then shellcheck deploy/devcontainer/install.sh; fi

cross:
	@mkdir -p $(DIST)
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; \
		echo "building $$os/$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build $(GOFLAGS) -ldflags '$(LDFLAGS)' \
			-o $(DIST)/$(BINARY)-$$os-$$arch $(PKG) || exit 1; \
	done

# Linux binaries + installer in a directory devcontainers can bind-mount read-only.
share: cross
	@mkdir -p $(SHARE_DIR)/dist
	cp $(DIST)/$(BINARY)-linux-amd64 $(DIST)/$(BINARY)-linux-arm64 $(SHARE_DIR)/dist/
	cp deploy/devcontainer/install.sh $(SHARE_DIR)/install.sh
	chmod 755 $(SHARE_DIR)/install.sh $(SHARE_DIR)/dist/*
	@# token copy for containers (they mount only this directory); refreshed on every `make share`
	@if [ -f "$(DATA_DIR)/token" ]; then install -m 600 "$(DATA_DIR)/token" $(SHARE_DIR)/token; else echo "note: no token yet; run make share again after the daemon's first start"; fi
	@echo "devcontainer share ready in $(SHARE_DIR)"

install-macos: build share
	@mkdir -p $(PREFIX)/bin $(LOG_DIR) $(dir $(AGENT_PLIST))
	cp bin/$(BINARY) $(PREFIX)/bin/$(BINARY).new && mv $(PREFIX)/bin/$(BINARY).new $(PREFIX)/bin/$(BINARY)
	sed 's|__HOME__|$(HOME)|g' deploy/macos/com.claude-bus.plist > $(AGENT_PLIST)
	@launchctl bootout gui/$(UID)/com.claude-bus 2>/dev/null || true
	@# bootout is asynchronous; wait until the old agent is gone before bootstrapping
	@for i in 1 2 3 4 5 6 7 8 9 10; do launchctl print gui/$(UID)/com.claude-bus >/dev/null 2>&1 || break; sleep 0.5; done
	launchctl bootstrap gui/$(UID) $(AGENT_PLIST)
	@sleep 1
	@if [ -f "$(DATA_DIR)/token" ]; then install -m 600 "$(DATA_DIR)/token" $(SHARE_DIR)/token; fi
	@$(PREFIX)/bin/$(BINARY) doctor || true
	@echo
	@echo "Next: $(PREFIX)/bin/$(BINARY) install-hooks --user"

restart-macos:
	launchctl kickstart -k gui/$(UID)/com.claude-bus

uninstall-macos:
	-launchctl bootout gui/$(UID)/com.claude-bus
	rm -f $(AGENT_PLIST)
	@echo "binary left at $(PREFIX)/bin/$(BINARY); data left in ~/Library/Application Support/claude-bus"

clean:
	rm -rf bin $(DIST)
