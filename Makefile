GO ?= go
BIN := bin/plasticturtle
SHIM := bin/plasticturtle-softnet-shim

# Default prefix is user-writable on purpose: no sudo, and go (often from a user
# profile) need not be on root's PATH. `make install PREFIX=/usr/local` also works.
PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin

# Stamped into the binary so `plasticturtle --version` reports something traceable rather
# than the literal string "dev".
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -ldflags "-X main.version=$(VERSION)"

.PHONY: check
check: fmt-check vet build test

.PHONY: fmt
fmt:
	gofmt -w .

.PHONY: fmt-check
fmt-check:
	@out="$$(gofmt -l . )"; \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

.PHONY: vet
vet:
	$(GO) vet ./...

.PHONY: build
build: $(BIN) $(SHIM)

# pt and its firewall shim are built together and live side by side: `pt setup`
# installs the shim it finds next to itself.
.PHONY: $(BIN)
$(BIN):
	$(GO) build $(LDFLAGS) -o $(BIN) ./cmd/plasticturtle

.PHONY: $(SHIM)
$(SHIM):
	$(GO) build $(LDFLAGS) -o $(SHIM) ./cmd/plasticturtle-softnet-shim

# Both binaries land in the same directory: `turtle setup` finds the shim next to
# plasticturtle. The turtle alias is a relative link, so it survives a moved prefix.
.PHONY: install
install: build
	install -d $(BINDIR)
	install -m 0755 $(BIN) $(SHIM) $(BINDIR)/
	ln -sf plasticturtle $(BINDIR)/turtle

.PHONY: test
test:
	$(GO) test -race ./...

# Opt-in end-to-end test against a real Tart image. Requires macOS, tart, and
# ghcr.io/cirruslabs/macos-tahoe-base pulled locally. Slow by nature: it boots
# a VM.
.PHONY: integration
integration:
	$(GO) test -race -count=1 -tags integration -timeout 30m ./...

.PHONY: clean
clean:
	rm -rf bin
