# kagent-crush-harness
#
# The targets CI runs, so what passes here passes there. `make check` is the
# gate: gofmt, go vet and the tests. The tests include one against a real
# Crush, which runs when the pinned release is on PATH and is skipped
# otherwise; with CRUSH_LIVE set, a missing or different Crush fails it
# instead. CI sets CRUSH_LIVE after `make crush`.
#
# `make crush` puts the pinned Crush release in ./bin, checked against the
# checksums Charm publishes with it. Linux only: the release binary is what
# the image carries and what CI tests against. On a Mac, install Crush
# yourself; the live test runs when `crush --version` matches.
#
# Bump together: CRUSH_VERSION and both checksums here (from the release's
# checksums.txt), and crushVersion in live_test.go.
#
# @joestump 12/16/2026 - Added when the harness moved out of stumpcloud/docker.

GO      ?= go
BIN_DIR := bin

CRUSH_VERSION       := 1.0.0
CRUSH_SHA256_X86_64 := 0f4b5c737e080a6d85dacc7b947523198732b543c89d98b686bf7a1d5dabb99e
CRUSH_SHA256_ARM64  := 5fa575b79f7546bf6a953b3077effd2026c30825ade12c0dfc67150eeff9ab3e

.PHONY: all build check lint fmt vet test crush clean

all: build check

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w" -o $(BIN_DIR)/kagent-crush-harness .

check: lint test

lint: fmt vet

fmt:
	@unformatted=$$(gofmt -l $$(git ls-files '*.go')); \
	if [ -n "$$unformatted" ]; then \
		echo "gofmt would reformat:"; echo "$$unformatted"; exit 1; \
	fi

vet:
	$(GO) vet ./...

# -count=1 keeps Go's test cache out of the gate: the cache does not know
# which Crush is on PATH, so a cached pass says nothing about this one.
test:
	$(GO) test -count=1 ./...

crush:
	@set -eu; \
	case "$$(uname -s)-$$(uname -m)" in \
		Linux-x86_64) asset=x86_64; sum=$(CRUSH_SHA256_X86_64) ;; \
		Linux-aarch64|Linux-arm64) asset=arm64; sum=$(CRUSH_SHA256_ARM64) ;; \
		*) echo "make crush: no pinned Crush for $$(uname -s)-$$(uname -m); install v$(CRUSH_VERSION) yourself" >&2; exit 1 ;; \
	esac; \
	tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	curl -fsSL --retry 3 -o "$$tmp/crush.tar.gz" \
		"https://github.com/charmbracelet/crush/releases/download/v$(CRUSH_VERSION)/crush_$(CRUSH_VERSION)_Linux_$$asset.tar.gz"; \
	echo "$$sum  $$tmp/crush.tar.gz" | sha256sum -c -; \
	tar -xzf "$$tmp/crush.tar.gz" -C "$$tmp" --strip-components=1; \
	mkdir -p $(BIN_DIR); install -m 0755 "$$tmp/crush" $(BIN_DIR)/crush; \
	$(BIN_DIR)/crush --version

clean:
	rm -rf $(BIN_DIR)
