APP        := cc-connect
MODULE     := github.com/chenhg5/cc-connect
CMD        := ./cmd/cc-connect
DIST       := dist

# Derive the build version from the checked-out Git state.
GIT_VERSION := $(if $(wildcard .git),$(shell git describe --tags --always --dirty))
VERSION     := $(if $(strip $(GIT_VERSION)),$(GIT_VERSION),dev)
COMMIT      := $(if $(wildcard .git),$(shell git rev-parse --short HEAD),none)
BUILD_TIME := $(shell date -u '+%Y-%m-%dT%H:%M:%SZ')

LDFLAGS := -s -w \
  -X main.version=$(VERSION) \
  -X main.commit=$(COMMIT) \
  -X main.buildTime=$(BUILD_TIME)

PLATFORMS := \
  linux/amd64 \
  linux/arm64 \
  darwin/amd64 \
  darwin/arm64 \
  windows/amd64 \
  windows/arm64

# ---------------------------------------------------------------------------
# Selective compilation via build tags.
#
# By default all agents and platforms are included. To build with only
# specific ones, set AGENTS and/or PLATFORMS_INCLUDE:
#
#   make build AGENTS=claudecode PLATFORMS_INCLUDE=feishu,telegram
#
# You can also exclude specific ones:
#
#   make build EXCLUDE=discord,dingtalk,qq,qqbot,line
# ---------------------------------------------------------------------------

# Single source of truth for the plugin lists. Names are written with the same
# separator the build tags use (underscores), so `filter-out` against user input
# cannot silently miss an entry. Platforms whose registered name contains a
# hyphen (wps-agentspace, wps-xiezuo) are listed with an underscore here; the
# tags derived from this list are what the plugin_*.go files actually gate on.
ALL_AGENTS    := acp antigravity claudecode codex copilot cursor devin gemini iflow kimi opencode pi qoder reasonix tmux
ALL_PLATFORMS := cloud_web dingtalk discord feishu googlechat line matrix max qq qqbot slack telegram tuitui webex wecom weibo weixin wps_agentspace wps_xiezuo yuanbao
ALL_EXTRAS    := web

COMMA := ,

# Compute exclusion tags from AGENTS / PLATFORMS_INCLUDE / EXCLUDE variables
_EXCLUDE_TAGS :=

# Normalize comma-separated user input into the form used by ALL_AGENTS and
# ALL_PLATFORMS: space-separated with dashes folded to underscores. Both lists
# already use underscores, and this lets operators type the registered name
# (`wps-agentspace`) as well as the tag form (`wps_agentspace`). Without the
# fold, `PLATFORMS_INCLUDE=wps-agentspace` would fail to match `wps_agentspace`
# and `filter-out` would silently emit `no_wps_agentspace` — excluding the very
# plugin that was asked for.
_normalize = $(subst -,_,$(subst $(COMMA), ,$(1)))

# Warn when user input names an agent/platform that is not in the lists above.
# Drifting lists used to fail silently (the requested plugin was dropped from a
# PLATFORMS_INCLUDE build, or an EXCLUDE was ignored); make it loud instead.
# EXCLUDE may name either kind, so it is checked against both lists.
_KNOWN_PLUGINS := $(sort $(ALL_AGENTS) $(ALL_PLATFORMS))
_unknown_agents    = $(filter-out $(ALL_AGENTS),$(call _normalize,$(AGENTS)))
_unknown_platforms = $(filter-out $(ALL_PLATFORMS),$(call _normalize,$(PLATFORMS_INCLUDE)))
_unknown_excludes  = $(filter-out $(_KNOWN_PLUGINS),$(call _normalize,$(EXCLUDE)))

ifdef AGENTS
  _WANTED_AGENTS := $(call _normalize,$(AGENTS))
  _EXCLUDE_AGENTS := $(filter-out $(_WANTED_AGENTS),$(ALL_AGENTS))
  _EXCLUDE_TAGS += $(addprefix no_,$(_EXCLUDE_AGENTS))
endif

ifdef PLATFORMS_INCLUDE
  _WANTED_PLATFORMS := $(call _normalize,$(PLATFORMS_INCLUDE))
  _EXCLUDE_PLATFORMS := $(filter-out $(_WANTED_PLATFORMS),$(ALL_PLATFORMS))
  _EXCLUDE_TAGS += $(addprefix no_,$(_EXCLUDE_PLATFORMS))
endif

ifdef EXCLUDE
  _EXCLUDE_TAGS += $(addprefix no_,$(call _normalize,$(EXCLUDE)))
endif

# Target-specific extras (build-noweb adds no_web). Recursively expanded — note
# `=` not `:=` — so target-specific assignments are visible at recipe time, and
# `$(sort ...)` dedupes so NO_WEB=1 on build-noweb is not a duplicate tag.
_EXTRA_TAGS  = $(if $(NO_WEB),no_web,)
_ALL_TAGS    = $(sort $(_EXCLUDE_TAGS) $(_EXTRA_TAGS) goolm)
_TAGS_FLAG   = $(if $(strip $(_ALL_TAGS)),-tags '$(strip $(_ALL_TAGS))',)

_UNDECLARED := $(strip $(if $(AGENTS),$(_unknown_agents)) $(if $(PLATFORMS_INCLUDE),$(_unknown_platforms)) $(if $(EXCLUDE),$(_unknown_excludes)))
ifneq ($(_UNDECLARED),)
$(warning unknown agent/platform in AGENTS/PLATFORMS_INCLUDE/EXCLUDE: $(_UNDECLARED) — add it to ALL_AGENTS/ALL_PLATFORMS in the Makefile)
endif

.PHONY: build run clean test test-fast test-full test-smoke test-e2e test-release test-release-local test-blackbox-smoke test-release-smoke test-performance pre-test lint release release-all web

web:
	@if [ ! -d web/node_modules ]; then cd web && npm install; fi
	cd web && npm run build

build: web
	go build $(_TAGS_FLAG) -ldflags "$(LDFLAGS)" -o $(APP) $(CMD)

# Keep the web assets out of the binary without discarding the AGENTS /
# PLATFORMS_INCLUDE / EXCLUDE selection: `no_web` has to travel in the same
# -tags value as the exclusion tags, because a repeated -tags flag replaces the
# earlier one instead of adding to it.
build-noweb: _EXTRA_TAGS := no_web
build-noweb:
	go build $(_TAGS_FLAG) -ldflags "$(LDFLAGS)" -o $(APP) $(CMD)

run: build
	./$(APP)

clean:
	rm -f $(APP)
	rm -rf $(DIST)

# ---------------------------------------------------------------------------
# Testing targets.
#
# test-fast:  Unit tests + smoke tests (< 2 min). Runs on every push.
# test-full:   Full test suite including regression (< 10 min). PR requirement.
# test-smoke:  Smoke tests only (< 1 min). Quick sanity check.
# test-e2e:    E2E and regression tests only.
# test-release: Full + performance benchmarks. Before release.
# pre-test:    Prerequisites (build + vet) before running tests.
# ---------------------------------------------------------------------------

pre-test:
	go build ./...
	go vet ./...

# Fast test: unit tests + smoke tests
test-fast: pre-test
	go test -parallel=4 -race ./...
	go test -parallel=4 -tags=smoke ./tests/e2e/...

# Full test: unit + smoke + regression (PR requirement)
test-full: pre-test
	go test -parallel=4 -race ./...
	go test -parallel=4 -tags=smoke ./tests/e2e/...
	go test -parallel=2 -tags=regression ./tests/e2e/...

# Smoke tests only
test-smoke: pre-test
	go test -v -tags=smoke ./tests/e2e/...

# E2E/regression tests only
test-e2e: pre-test
	go test -v -tags=regression ./tests/e2e/...

# Performance benchmarks only
test-performance: pre-test
	go test -bench=. -benchmem -tags=performance ./tests/performance/...

# Release test: full + performance benchmarks
test-release: pre-test
	go test -parallel=4 -race ./...
	go test -parallel=4 -tags=smoke ./tests/e2e/...
	go test -parallel=2 -tags=regression ./tests/e2e/...
	go test -bench=. -benchmem -tags=performance ./tests/performance/...

# Release-local gate: deterministic release checks that do not require real IM
# credentials, real provider accounts, or supervisor-managed services.
test-release-local:
	go test ./tests/release_local/...
	go test ./config
	go test ./core -run 'TestEngineSendToSessionWithAttachments|TestProcessInteractiveEvents_SuppressesDuplicateSideChannelText|TestCmdList_AllSessionsVisibleAfterRepeatedNew|TestCmdList_SessionVisibleDuringAgentProcessing|TestEngine_Alias|TestEngine_BannedWords|TestEngine_DisabledCommands'
	go test ./platform/feishu -run 'TestUserIDFromEventFallsBackToUserID|TestResolveUserNameSkipsInvalidLookupID|TestNew_CanDisableInteractiveCards'

# Blackbox smoke: in-process engine and the real binary (driven through its
# bridge WebSocket) across platform capability profiles. Needs one agent CLI
# on PATH; agent turns use the scripted fake model (tests/blackbox/fakemodel),
# so no model key is needed. TestSmoke_AgentTurn uses a real model and skips
# without credentials. Point CC_BLACKBOX_BINARY at a built artifact to test
# it instead of the current tree.
test-blackbox-smoke:
	go test -tags blackbox -count=1 -race ./tests/blackbox/smoke/

# Release smoke: the pre-release gate. Same suite, but fail-closed: the agents
# in CC_BLACKBOX_REQUIRE_AGENTS (default claudecode,codex) must be installed,
# otherwise the run fails instead of skipping their scenarios. Set
# CC_BLACKBOX_BINARY=dist/cc-connect-<ver>-<os>-<arch> to test the release
# artifact itself instead of building the current tree.
RELEASE_SMOKE_AGENTS ?= claudecode,codex
test-release-smoke:
	CC_BLACKBOX_REQUIRE_AGENTS=$(RELEASE_SMOKE_AGENTS) go test -tags blackbox,no_web -count=1 -race -timeout=30m ./tests/blackbox/fakemodel/ ./tests/blackbox/helper/ ./tests/blackbox/smoke/

# Legacy: runs unit tests only
test:
	go test -v ./...

lint:
	golangci-lint run ./...

release-all: web clean
	@mkdir -p $(DIST)
	@$(foreach platform,$(PLATFORMS), \
		$(eval GOOS   := $(word 1,$(subst /, ,$(platform)))) \
		$(eval GOARCH := $(word 2,$(subst /, ,$(platform)))) \
		$(eval EXT    := $(if $(filter windows,$(GOOS)),.exe,)) \
		$(eval OUT    := $(DIST)/$(APP)-$(VERSION)-$(GOOS)-$(GOARCH)$(EXT)) \
		echo "Building $(OUT)" && \
		GOOS=$(GOOS) GOARCH=$(GOARCH) CGO_ENABLED=0 \
			go build $(_TAGS_FLAG) -ldflags "$(LDFLAGS)" -o $(OUT) $(CMD) && \
	) true
	@echo "Packaging archives..."
	@cd $(DIST) && for f in $(APP)-*; do \
		case "$$f" in \
			*.tar.gz|*.zip) continue ;; \
			*.exe) zip "$${f%.exe}.zip" "$$f" ;; \
			*)     tar czf "$$f.tar.gz" "$$f" ;; \
		esac; \
	done
	@cd $(DIST) && sha256sum * > checksums.txt
	@echo "Done. Binaries and archives in $(DIST)/"

release:
	@if [ -z "$(TARGET)" ]; then \
		echo "Usage: make release TARGET=linux/amd64"; \
		echo "Available: $(PLATFORMS)"; \
		exit 1; \
	fi
	@mkdir -p $(DIST)
	$(eval GOOS   := $(word 1,$(subst /, ,$(TARGET))))
	$(eval GOARCH := $(word 2,$(subst /, ,$(TARGET))))
	$(eval EXT    := $(if $(filter windows,$(GOOS)),.exe,))
	$(eval OUT    := $(DIST)/$(APP)-$(VERSION)-$(GOOS)-$(GOARCH)$(EXT))
	GOOS=$(GOOS) GOARCH=$(GOARCH) CGO_ENABLED=0 \
		go build $(_TAGS_FLAG) -ldflags "$(LDFLAGS)" -o $(OUT) $(CMD)
	@echo "Built: $(OUT)"
