# pi-router — build, package, and deploy.
#
# The router is arm64 Debian; builds happen on the workstation and ship as a
# .deb. Nothing in this Makefile requires a toolchain on the router itself.

SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := build

COMMIT ?= $(shell git rev-parse --short=7 HEAD 2>/dev/null || echo unknown)
DATE   ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

# A Debian version must begin with a digit, so `git describe --always` on an
# untagged repository — which returns a bare commit hash — is not usable as
# one. Untagged builds therefore get 0.0.0+git<sha>, which sorts below every
# real release and still names the commit it came from.
DESCRIBE := $(shell git describe --tags --abbrev=7 2>/dev/null)
DIRTY    := $(shell test -n "$$(git status --porcelain 2>/dev/null)" && echo +dirty)
VERSION  ?= $(patsubst v%,%,$(if $(DESCRIBE),$(DESCRIBE),0.0.0+git$(COMMIT)))$(DIRTY)

GOARCH ?= arm64
GOOS   ?= linux
VPS_GOARCH ?= amd64
VPS_GOOS   ?= linux

BUILD_DIR := build
DIST_DIR  := dist
UI_DIR    := web/ui
UI_DIST   := $(UI_DIR)/dist

# CGO stays off so the arm64 cross-build needs no toolchain: the SQLite driver
# is pure Go for exactly this reason.
export CGO_ENABLED := 0

LDFLAGS := -s -w \
	-X main.version=$(VERSION) \
	-X main.commit=$(COMMIT) \
	-X main.buildDate=$(DATE)

BINARIES := routerd routerweb routerctl

# Deployment target. Override on the command line: make deploy PI=router.local
PI      ?= pi
PI_SUDO ?= sudo

# Every target below opens at least one connection, and some open several.
# Sharing a master makes the second and later ones a channel on an existing
# session rather than another handshake — which over a wireless hop is the
# difference between a fifth of a second and none.
#
# ControlPersist keeps it warm between commands, so `make converge` right
# after `make deploy` costs nothing to connect. The socket lives under the
# build directory rather than ~/.ssh so this leaves nothing behind in the
# operator's own configuration; `make clean` removes it with everything else.
SSH_CONTROL := $(BUILD_DIR)/ssh
SSH_MUX     := -o ControlMaster=auto -o ControlPath=$(SSH_CONTROL)/%C -o ControlPersist=120
SSH         := ssh $(SSH_MUX)
SCP         := scp $(SSH_MUX)

.PHONY: ssh-control
ssh-control:
	@mkdir -p $(SSH_CONTROL) && chmod 700 $(SSH_CONTROL)

.PHONY: help
help: ## Show this help
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) \
		| awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

# --- build ------------------------------------------------------------------

.PHONY: ui
ui: $(UI_DIST) ## Build the dashboard

$(UI_DIST): $(UI_DIR)/package.json $(UI_DIR)/package-lock.json \
	$(UI_DIR)/vite.config.js $(UI_DIR)/index.html $(UI_DIR)/admin.html \
	$(shell find $(UI_DIR)/src -type f 2>/dev/null)
	cd $(UI_DIR) && npm ci --no-audit --no-fund && npm run build
	@touch $(UI_DIST)

.PHONY: build
build: ui ## Cross-compile every binary for the router
	@mkdir -p $(BUILD_DIR)
	@for binary in $(BINARIES); do \
		echo "  GO  $$binary ($(GOOS)/$(GOARCH))"; \
		GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -ldflags '$(LDFLAGS)' \
			-o $(BUILD_DIR)/$$binary ./cmd/$$binary; \
	done
	@ls -lh $(BUILD_DIR)

.PHONY: build-host
build-host: ui ## Build for the local machine, for development
	@mkdir -p $(BUILD_DIR)
	@for binary in $(BINARIES); do \
		go build -ldflags '$(LDFLAGS)' -o $(BUILD_DIR)/$$binary ./cmd/$$binary; \
	done

.PHONY: vps-cache
vps-cache: ## Build the standalone VPS cache
	@mkdir -p $(BUILD_DIR)
	GOOS=$(VPS_GOOS) GOARCH=$(VPS_GOARCH) go build -trimpath -ldflags '$(LDFLAGS)' \
		-o $(BUILD_DIR)/routercache ./cmd/routercache

# --- quality ----------------------------------------------------------------

.PHONY: test
test: ## Run the Go test suite
	go test ./...

.PHONY: test-ui
test-ui: ## Run the UI unit and static checks
	cd $(UI_DIR) && npm test && npm run check

.PHONY: test-race
test-race: ## Run tests with the race detector
	CGO_ENABLED=1 go test -race ./...

.PHONY: cover
cover: ## Report test coverage
	go test -coverprofile=$(BUILD_DIR)/coverage.out ./...
	go tool cover -func=$(BUILD_DIR)/coverage.out | tail -1

.PHONY: lint
lint: ## Vet, staticcheck, and check formatting
	go vet ./...
	@command -v staticcheck >/dev/null || go install honnef.co/go/tools/cmd/staticcheck@latest
	staticcheck ./...
	@unformatted=$$(gofmt -l cmd internal web); \
	if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi

.PHONY: vuln
vuln: ## Check dependencies for known vulnerabilities
	@command -v govulncheck >/dev/null || go install golang.org/x/vuln/cmd/govulncheck@latest
	govulncheck ./...

.PHONY: check
check: lint test test-ui ui ## Everything CI runs

# --- packaging --------------------------------------------------------------

.PHONY: deb
deb: build ## Build the arm64 .deb
	@case '$(VERSION)' in [0-9]*) ;; *) \
		echo "VERSION '$(VERSION)' does not start with a digit; dpkg will refuse it"; \
		exit 1 ;; esac
	@mkdir -p $(DIST_DIR)
	@command -v nfpm >/dev/null || go install github.com/goreleaser/nfpm/v2/cmd/nfpm@latest
	VERSION=$(VERSION) nfpm package \
		--config packaging/nfpm.yaml --packager deb --target $(DIST_DIR)/
	@ls -lh $(DIST_DIR)/*.deb

# --- deployment -------------------------------------------------------------

.PHONY: deploy
deploy: deb ## Install the .deb on the router and verify it came back healthy
	@scripts/deploy.sh "$(PI)" "$(DIST_DIR)" "$(VERSION)"

.PHONY: converge
converge: ssh-control ## Apply site.toml to the router without reinstalling
	@test -f site.toml || { echo "site.toml is missing; copy deploy/site.example.toml"; exit 1; }
	$(SCP) -q site.toml secrets.toml $(PI):/tmp/
	$(SSH) -t $(PI) '$(PI_SUDO) install -m 0640 -o root -g pi-router /tmp/site.toml /etc/pi-router/router.toml && \
		$(PI_SUDO) install -m 0600 -o root -g root /tmp/secrets.toml /etc/pi-router/secrets.toml && \
		rm -f /tmp/site.toml /tmp/secrets.toml && \
		$(PI_SUDO) routerctl converge'

.PHONY: converge-check
converge-check: ssh-control ## Show what converge would change, without changing anything
	$(SCP) -q site.toml $(PI):/tmp/site.toml
	$(SSH) -t $(PI) '$(PI_SUDO) routerctl converge --dry-run --config /tmp/site.toml; rm -f /tmp/site.toml'

.PHONY: status
status: ssh-control ## Print the router's current status
	$(SSH) $(PI) '$(PI_SUDO) routerctl status'

.PHONY: logs
logs: ssh-control ## Follow the daemon logs on the router
	$(SSH) $(PI) '$(PI_SUDO) journalctl -u routerd -u routerweb -f -n 100'

.PHONY: rollback
rollback: ## Reinstall the previously installed .deb on the router
	@scripts/rollback.sh "$(PI)"

# --- the relay host ---------------------------------------------------------
#
# The other half of remote access, on a machine that is not the router.
# Override the target: make vps-install VPS=relay.example.net

VPS      ?= vps
VPS_SUDO ?= sudo
VPS_DIR  := /tmp/pi-router-vps

.PHONY: vps-install
vps-install: ## Install the relay host's half of remote access
	@test -f deploy/vps/relay.env || \
		{ echo "deploy/vps/relay.env is missing; copy relay.example.env"; exit 1; }
	@$(MAKE) --no-print-directory vps-stage
	$(SSH) -t $(VPS) 'cd $(VPS_DIR) && $(VPS_SUDO) ./install.sh relay.env; \
		rm -rf $(VPS_DIR)'

.PHONY: vps-status
PING_RELAY_PORT ?= 24445

.PHONY: vps-pingrelay
vps-pingrelay: ssh-control ## Build and install the ping relay helper on the relay host
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 GOOS=$(VPS_GOOS) GOARCH=$(VPS_GOARCH) go build -trimpath -ldflags '$(LDFLAGS)' \
		-o $(BUILD_DIR)/pingrelay-$(VPS_GOARCH) ./cmd/pingrelay
	$(SSH) $(VPS) 'rm -rf $(VPS_DIR) && mkdir -m 0700 -p $(VPS_DIR)'
	$(SCP) -q $(BUILD_DIR)/pingrelay-$(VPS_GOARCH) deploy/vps/pingrelay-install.sh \
		deploy/vps/templates/pi-router-pingrelay.service $(VPS):$(VPS_DIR)/
	$(SSH) $(VPS) 'cd $(VPS_DIR) && $(VPS_SUDO) ./pingrelay-install.sh pingrelay-$(VPS_GOARCH) $(PING_RELAY_PORT); \
		rm -rf $(VPS_DIR)'

vps-status: ## Check the relay host end to end
	@$(MAKE) --no-print-directory vps-stage
	$(SSH) -t $(VPS) 'cd $(VPS_DIR) && $(VPS_SUDO) ./status.sh; rm -rf $(VPS_DIR)'

# relay.env carries a tunnel token path and a public key, not secrets — but it
# still goes to a directory only its owner can read, and is removed after.
.PHONY: vps-stage
vps-stage: ssh-control
	$(SSH) $(VPS) 'rm -rf $(VPS_DIR) && mkdir -m 0700 -p $(VPS_DIR)'
	$(SCP) -q -r deploy/vps/. docs/remote-access.md $(VPS):$(VPS_DIR)/

# --- development ------------------------------------------------------------

.PHONY: dev
dev: ## Run the console locally against a scratch database
	@scripts/dev.sh

.PHONY: clean
clean: ## Remove build output
	rm -rf $(BUILD_DIR) $(DIST_DIR) $(UI_DIST)

.PHONY: tidy
tidy: ## Tidy and verify module dependencies
	go mod tidy
	go mod verify
