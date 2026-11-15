# Targets: test (vet, gofmt, tests), race, cover, build, install, uninstall, clean,
# test-s3 (the S3 tests against Garage and RustFS, see scripts/test-s3.sh).
#
# make install puts the binary into the first directory of $PATH that is
# absolute, exists, is writable and is not an sbin, and says where.
# make install BINDIR=<dir> puts it there instead, creating the directory.

BIN     := simple-backuper
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all test race cover build install uninstall clean test-s3

all: test build

test:
	go vet ./...
	@test -z "$$(gofmt -l .)" || { echo "gofmt: files need formatting:"; gofmt -l .; exit 1; }
	go test ./...

race:
	go test -race ./...

cover:
	go test -coverprofile=cover.out ./...
	go tool cover -func=cover.out | tail -1

test-s3:
	scripts/test-s3.sh

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) .

# path_dirs lists the candidate directories of $PATH, one per line.
define path_dirs
IFS=:; for d in $$PATH; do \
	case "$$d" in */sbin) continue;; /*) ;; *) continue;; esac; \
	[ -d "$$d" ] && echo "$$d"; \
done; unset IFS
endef

install: build
	@dir='$(BINDIR)'; \
	if [ -z "$$dir" ]; then \
		for d in $$($(path_dirs)); do \
			if [ -w "$$d" ]; then dir="$$d"; break; fi; \
		done; \
	fi; \
	if [ -z "$$dir" ]; then \
		echo "make install: no writable directory in PATH; try: make install BINDIR=~/.local/bin, or sudo make install" >&2; \
		exit 1; \
	fi; \
	install -d "$$dir" && install -m 0755 '$(BIN)' "$$dir/$(BIN)" || exit 1; \
	echo "installed $$dir/$(BIN)"; \
	case ":$$PATH:" in *":$$dir:"*) ;; *) echo "note: $$dir is not in PATH";; esac

uninstall:
	@dir='$(BINDIR)'; \
	if [ -z "$$dir" ]; then \
		for d in $$($(path_dirs)); do \
			if [ -f "$$d/$(BIN)" ]; then dir="$$d"; break; fi; \
		done; \
	fi; \
	if [ -z "$$dir" ] || [ ! -f "$$dir/$(BIN)" ]; then echo "$(BIN) is not installed in PATH"; exit 0; fi; \
	rm -f "$$dir/$(BIN)" && echo "removed $$dir/$(BIN)"

clean:
	rm -f $(BIN) cover.out
