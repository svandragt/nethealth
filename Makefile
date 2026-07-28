BINARY := nethealth
PREFIX ?= $(HOME)/.local
BINDIR := $(PREFIX)/bin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)

.PHONY: all build install uninstall run quick check fmt vet clean

all: build

build:
	go build -ldflags '$(LDFLAGS)' -o $(BINARY) .

# Installs to ~/.local/bin by default. Override with PREFIX=/usr/local.
install: build
	@mkdir -p $(BINDIR)
	install -m 0755 $(BINARY) $(BINDIR)/$(BINARY)
	@echo "installed $(BINDIR)/$(BINARY)"
	@command -v $(BINARY) >/dev/null || echo "warning: $(BINDIR) is not on your PATH"

uninstall:
	rm -f $(BINDIR)/$(BINARY)

run: build
	./$(BINARY)

quick: build
	./$(BINARY) -quick

check: fmt vet build

fmt:
	go fmt ./...

vet:
	go vet ./...

clean:
	rm -f $(BINARY)
