BINARY    := famclaw
BUILD_DIR := ./bin
CMD       := ./cmd/famclaw
VERSION   := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
# honeybadger scanner version that famclaw ships against. Bump in lockstep
# with internal/honeybadger/types.go.HoneyBadgerVersion.
HONEYBADGER_VERSION := v0.6.2
LDFLAGS   := -ldflags "-s -w -X main.Version=$(VERSION)"

.PHONY: all build run dev test test-scripts opa-test behavioral cross clean install install-service install-rpi install-systemd install-launchd build-seccheck install-scanner cross-rpi3 cross-rpi4 cross-rpi5 cross-android cross-mac-intel cross-mac-arm cross-linux64 re-vendor-baseline

## build: Build for current machine
build:
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 go build -buildvcs=false $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY) $(CMD)
	@echo "✅ $(BUILD_DIR)/$(BINARY)"

## run: Build and run with default config
run: build
	$(BUILD_DIR)/$(BINARY) --config config.yaml

## dev: Run with live reload (requires watchexec: brew install watchexec)
dev:
	watchexec -r -e go,html,js,css,rego,yaml -- $(MAKE) run

## test: Run all tests
test:
	go test ./... -v

## test-scripts: Shellcheck and exercise install-rpi.sh atomic binary install
test-scripts:
	shellcheck -x scripts/install-rpi.sh scripts/test-install-rpi.sh
	./scripts/test-install-rpi.sh

## opa-test: Run OPA policy unit tests
opa-test:
	opa test internal/policy/policies/family/ internal/policy/policies/data/ -v

## behavioral: Run prompt behavioral probes against the local Ollama (opt-in, slow).
##   Optional: JSON_SUMMARY=<path> writes a machine-readable run summary (issue #517).
behavioral:
	OLLAMA_URL=$${OLLAMA_URL:-http://localhost:11434} CGO_ENABLED=0 \
		go test -tags ollama_behavioral ./internal/prompt/... -count=1 -v -timeout 600s $(if $(JSON_SUMMARY),-json-summary $(JSON_SUMMARY),)

## cross: Build for all supported platforms
cross: cross-rpi3 cross-rpi4 cross-android cross-mac-intel cross-mac-arm cross-linux64

## cross-rpi3: Raspberry Pi 2/3/Zero (ARMv7)
cross-rpi3:
	@mkdir -p $(BUILD_DIR)
	GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 \
		go build -buildvcs=false $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY)-linux-armv7 $(CMD)
	@echo "✅ RPi 2/3/Zero → $(BUILD_DIR)/$(BINARY)-linux-armv7"

## cross-rpi4: Raspberry Pi 4/5 (ARM64)
cross-rpi4:
	@mkdir -p $(BUILD_DIR)
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
		go build -buildvcs=false $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY)-linux-arm64 $(CMD)
	@echo "✅ RPi 4/5 → $(BUILD_DIR)/$(BINARY)-linux-arm64"

cross-rpi5: cross-rpi4   # RPi 5 uses same arm64 binary

## cross-android: Old Android phones via Termux (arm64 + armv7)
cross-android:
	@mkdir -p $(BUILD_DIR)
	GOOS=android GOARCH=arm64 CGO_ENABLED=0 \
		go build -buildvcs=false $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY)-android-arm64 $(CMD)
	GOOS=android GOARCH=arm GOARM=7 CGO_ENABLED=0 \
		go build -buildvcs=false $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY)-android-armv7 $(CMD)
	@echo "✅ Android → $(BUILD_DIR)/$(BINARY)-android-*"

## cross-mac-intel: Mac Intel
cross-mac-intel:
	@mkdir -p $(BUILD_DIR)
	GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 \
		go build -buildvcs=false $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY)-darwin-amd64 $(CMD)

## cross-mac-arm: Mac Apple Silicon / Mac Mini M-series
cross-mac-arm:
	@mkdir -p $(BUILD_DIR)
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 \
		go build -buildvcs=false $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY)-darwin-arm64 $(CMD)

## cross-linux64: Generic Linux x86_64
cross-linux64:
	@mkdir -p $(BUILD_DIR)
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 \
		go build -buildvcs=false $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY)-linux-amd64 $(CMD)

## install-scanner: Install the HoneyBadger security scanner binary (dependency of famclaw seccheck)
install-scanner:
	@echo "Fetching honeybadger $$(HONEYBADGER_VERSION)..." 
	go install github.com/famclaw/honeybadger/cmd/honeybadger@$(HONEYBADGER_VERSION)
	@echo ✅ honeybadger scanner installed to $$(go env GOPATH)/bin"

## install: Install binary to /usr/local/bin (atomic rename; never overwrites a running binary)
install: install-scanner build
	@TMP="/usr/local/bin/.$(BINARY).tmp.$$$$" ; \
	sudo cp $(BUILD_DIR)/$(BINARY) "$$TMP" && \
	sudo chmod +x "$$TMP" && \
	sudo mv -f "$$TMP" /usr/local/bin/$(BINARY) || sudo rm -f "$$TMP"

## install-rpi: Deploy to RPi over SSH (set RPI_HOST env var)
## Installs via atomic rename (issue #317): upload to /tmp, then a same-directory
## tmp + mv -f on the Pi, so a failed upload can never clobber the live binary
## and no stop/start window is needed. A trap on the remote side removes the
## upload and any partial tmp file even when the swap fails, so repeated failed
## runs leave no residue. The service is restarted afterwards to pick up the
## new binary.
install-rpi: cross-rpi4
ifndef RPI_HOST
	$(error RPI_HOST is not set. Usage: RPI_HOST=pi@192.168.1.x make install-rpi)
endif
	@TS=$$(date +%s) ; \
	scp $(BUILD_DIR)/$(BINARY)-linux-arm64 $(RPI_HOST):/tmp/famclaw-rpi.$$TS && \
	ssh $(RPI_HOST) "sudo sh -c 'trap \"rm -f /tmp/famclaw-rpi.$$TS /usr/local/bin/.famclaw.tmp.$$TS\" EXIT; cat /tmp/famclaw-rpi.$$TS > /usr/local/bin/.famclaw.tmp.$$TS && chmod +x /usr/local/bin/.famclaw.tmp.$$TS && mv -f /usr/local/bin/.famclaw.tmp.$$TS /usr/local/bin/$(BINARY)'" && \
	ssh $(RPI_HOST) "sudo systemctl restart famclaw"
	@echo "✅ Deployed to $(RPI_HOST)"

## install-service: Install as a systemd service (Linux) or launchd (Mac)
install-service:
	@if [ "$$(uname)" = "Darwin" ]; then $(MAKE) install-launchd; else $(MAKE) install-systemd; fi

install-systemd: install
	sudo cp scripts/famclaw.service /etc/systemd/system/
	sudo systemctl daemon-reload
	sudo systemctl enable famclaw
	sudo systemctl start famclaw
	@echo "✅ systemd service running. Logs: journalctl -u famclaw -f"

install-launchd: install
	# Install under the launchd label name (com.famclaw.famclaw.plist) so
	# scripts/update.sh finds it; launchd convention is filename == Label.
	cp scripts/com.famclaw.plist ~/Library/LaunchAgents/com.famclaw.famclaw.plist
	sed -i '' "s|FAMCLAW_DIR|$(shell pwd)|g" ~/Library/LaunchAgents/com.famclaw.famclaw.plist
	sed -i '' "s|CURRENT_USER|$(shell whoami)|g" ~/Library/LaunchAgents/com.famclaw.famclaw.plist
	mkdir -p $(shell pwd)/logs
	launchctl load ~/Library/LaunchAgents/com.famclaw.famclaw.plist
	@echo "✅ launchd service running. Logs: tail -f $(shell pwd)/logs/famclaw.log"

## build-seccheck: Build seccheck binary for all targets
build-seccheck:
	@mkdir -p $(BUILD_DIR)/seccheck
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
		go build -buildvcs=false $(LDFLAGS) -o $(BUILD_DIR)/seccheck/seccheck-linux-arm64 ./skills-repo/seccheck/bin/
	GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 \
		go build -buildvcs=false $(LDFLAGS) -o $(BUILD_DIR)/seccheck/seccheck-linux-armv7 ./skills-repo/seccheck/bin/
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 \
		go build -buildvcs=false $(LDFLAGS) -o $(BUILD_DIR)/seccheck/seccheck-linux-amd64 ./skills-repo/seccheck/bin/
	@echo "✅ seccheck binaries: $(BUILD_DIR)/seccheck/"

## re-vendor-baseline: Refresh internal/webfilter/baseline.txt from CC0 Aegis Blocklist
## Fetches the Aegis "Core (Always Blocked)" grade, applies FamClaw's curation
## (drops mainstream-communication / social / news / support hosts; adds known
## typo-squats of known-good hosts the <= 1 edit-distance heuristic does not
## flag), and writes the result. Review the diff before committing.
re-vendor-baseline:
	@echo "Refreshing bundled kid-safe baseline from Aegis Blocklist (CC0)..."
	@set -euo pipefail; \
	OUT="internal/webfilter/baseline.txt"; \
	TMP="$$(mktemp)"; EXCL="$$(mktemp)"; ADD="$$(mktemp)"; \
	trap 'rm -f "$$TMP" "$$EXCL" "$$ADD" "$$OUT.tmp"' EXIT; \
	curl -fsSL --max-time 60 \
	  "https://raw.githubusercontent.com/0xDarkMatter/aegis-blocklist/master/grades/core.txt" \
	  | awk '!/^#/ && NF {gsub(/[[:space:]]+$$/,""); print tolower($$0)}' | sort -u > "$$TMP"; \
	printf '%s\n' "discord.com" "discordapp.com" "telegram.me" "telegram.org" \
	  "odysee.com" "rumble.com" "truthsocial.com" "gettr.com" \
	  "tellonym.me" "ngl.link" "infowars.com" "thegatewaypundit.com" \
	  "zerohedge.com" "naturalnews.com" "newswars.com" "beforeitsnews.com" \
	  "edsupportforum.com" > "$$EXCL"; \
	printf '%s\n' "faceb00k.com" > "$$ADD"; \
	{ \
	  echo "# FamClaw bundled kid-safe baseline (CC0-sourced)"; \
	  echo "# Source: Aegis Blocklist \"Core (Always Blocked)\" — https://github.com/0xDarkMatter/aegis-blocklist"; \
	  echo "# License: CC0 1.0 Universal (public domain)"; \
	  echo "# Refreshed: $$(date -u +%F) via make re-vendor-baseline"; \
	  echo "# Curation: drops 17 mainstream comm/social/news/support hosts that would"; \
	  echo "#   false-positive on normal family use, and adds known typo-squats of"; \
	  echo "#   known-good hosts that the <= 1 edit-distance heuristic does not flag"; \
	  echo "#   (currently faceb00k.com, a known typo-squat of facebook.com; see the"; \
	  echo "#   ADD list in \`make re-vendor-baseline\`). See upstream categories/ for"; \
	  echo "#   details."; \
	  echo ""; \
	} > "$$OUT.tmp"; \
	{ grep -vxF -f "$$EXCL" "$$TMP"; cat "$$ADD"; } | sort -u >> "$$OUT.tmp"; \
	rm -f "$$TMP" "$$EXCL" "$$ADD"; \
	mv "$$OUT.tmp" "$$OUT"; \
	N=$$(grep -cvE '^(#|$$)' "$$OUT"); \
	echo "✅ Wrote $$OUT ($$N hosts). Review with: git diff $$OUT"

## clean: Remove build artifacts
clean:
	rm -rf $(BUILD_DIR)
	go clean

help:
	@grep -E '^##' Makefile | sed 's/## /  /'
