# Targets: test (vet, gofmt, tests), race, cover, fuzz, build, install, uninstall, clean,
# test-s3 (the S3 tests against Garage and RustFS, see scripts/test-s3.sh),
# gui / test-gui / install-gui (C++17, pkg-config and Qt 6 Widgets required).
# next-version / release (BUMP=patch|minor|major, or TAG=vX.Y.Z) / rerelease.
#
# make install puts the binaries into the first writable bin directory of
# $PATH, or into BINDIR. It includes the GUI when Qt 6 Widgets is available.
# WITH_GUI=0 installs only the CLI; DESKTOPDIR overrides the menu directory.

BIN     := simple-backuper
GUI_BIN := $(BIN)-gui
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
WITH_GUI ?= $(shell pkg-config --exists Qt6Widgets 2>/dev/null && echo 1)
export BINDIR DESKTOPDIR
BUMP ?= patch
export BUMP TAG YES
FUZZTIME ?= 5m
FUZZ_WORKERS ?= 2
FUZZ_MINIMIZE ?= 2s
FUZZ_FLAGS = -run '^$$' -fuzztime=$(FUZZTIME) -fuzzminimizetime=$(FUZZ_MINIMIZE) -parallel=$(FUZZ_WORKERS)

.PHONY: all test race cover fuzz fuzz-history fuzz-retention build install uninstall clean test-s3
.PHONY: gui test-gui install-gui
.PHONY: next-version release rerelease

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

fuzz: fuzz-history fuzz-retention

fuzz-history:
	go test ./app $(FUZZ_FLAGS) -fuzz '^FuzzBackupHistory$$'

fuzz-retention:
	go test ./app $(FUZZ_FLAGS) -fuzz '^FuzzBackupRetention$$'

test-s3:
	scripts/test-s3.sh

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) .

next-version:
	@sh scripts/release.sh next-version

release:
	@sh scripts/release.sh release

rerelease:
	@sh scripts/release.sh rerelease

# Qt never enters the static CLI or the default test/build targets.
gui:
	CGO_ENABLED=1 go build -tags gui -ldflags "$(LDFLAGS)" -o $(GUI_BIN) ./cmd/simple-backuper-gui

test-gui:
	QT_QPA_PLATFORM=offscreen CGO_ENABLED=1 go test -tags gui ./cmd/simple-backuper-gui

# find_bin_dir uses BINDIR, or finds the first absolute PATH directory
# satisfying the caller's shell test.
define find_bin_dir
dir="$${BINDIR:-}"; \
if [ -z "$$dir" ]; then \
	set -f; IFS=:; for d in $$PATH; do \
		case "$$d" in */sbin) continue;; /*) ;; *) continue;; esac; \
		if $(1); then dir="$$d"; break; fi; \
	done; unset IFS; set +f; \
fi
endef

define find_desktop_dir
desktopdir="$${DESKTOPDIR:-}"; \
if [ -z "$$desktopdir" ]; then \
	if [ "$$(id -u)" -eq 0 ]; then desktopdir=/usr/local/share/applications; \
	else case "$${XDG_DATA_HOME:-}" in \
		/*) desktopdir="$$XDG_DATA_HOME/applications";; \
		*) desktopdir="$$HOME/.local/share/applications";; \
	esac; fi; \
fi
endef

install: build $(if $(filter 1,$(WITH_GUI)),gui)
install-gui: build gui
# The launcher uses an absolute path because desktop sessions may have a
# different PATH. Exec quoting is applied on top of desktop-entry escaping.
install install-gui:
	@$(call find_bin_dir,[ -d "$$d" ] && [ -w "$$d" ]); \
	if [ -z "$$dir" ]; then \
		echo "make install: no writable directory in PATH; try: make install BINDIR=~/.local/bin, or sudo make install" >&2; \
		exit 1; \
	fi; \
	install -d "$$dir" && install -m 0755 '$(BIN)' "$$dir/$(BIN)" || exit 1; \
	echo "installed $$dir/$(BIN)"; \
	case ":$$PATH:" in *":$$dir:"*) ;; *) echo "note: $$dir is not in PATH";; esac; \
	if [ "$@" = install-gui ] || [ -n "$(filter 1,$(WITH_GUI))" ]; then \
		$(find_desktop_dir); \
		install -m 0755 '$(GUI_BIN)' "$$dir/$(GUI_BIN)" && install -d "$$desktopdir" || exit 1; \
		case "$$dir" in /*) ;; *) dir="$$PWD/$$dir";; esac; \
		exec_path=$$(printf '%s' "$$dir/$(GUI_BIN)" | sed 's/\\/\\\\\\\\/g; s/["$$`]/\\\\&/g; s/%/%%/g'); \
		(umask 022; printf '%s\n' '[Desktop Entry]' 'Type=Application' \
			'Name=Simple Backuper' 'Comment=Back up and restore files' \
			"Exec=/usr/bin/env \"$$exec_path\"" 'Icon=drive-harddisk' 'Terminal=false' \
			'Categories=System;' > "$$desktopdir/$(GUI_BIN).desktop") || exit 1; \
		echo "installed $$dir/$(GUI_BIN) and $$desktopdir/$(GUI_BIN).desktop"; \
	fi

uninstall:
	@$(call find_bin_dir,[ -f "$$d/$(BIN)" ] || [ -f "$$d/$(GUI_BIN)" ]); \
	$(find_desktop_dir); \
	if [ -n "$$dir" ]; then \
		for file in "$$dir/$(BIN)" "$$dir/$(GUI_BIN)"; do \
			if [ -f "$$file" ]; then rm -f "$$file" || exit 1; echo "removed $$file"; fi; \
		done; \
	fi; \
	file="$$desktopdir/$(GUI_BIN).desktop"; \
	if [ -f "$$file" ]; then rm -f "$$file" || exit 1; echo "removed $$file"; fi

clean:
	rm -f $(BIN) $(GUI_BIN) cover.out
