BINARY      ?= forge
# The build stamp comes from git describe so `--version` reports the release tag
# plus the extra commits and the dirty flag when the tree is not pristine:
# v1.2.3, v1.2.3-4-gabc1234, v1.2.3-4-gabc1234-dirty. No git, or no tag, falls
# back to the short commit and finally to "dev". Override with `make VERSION=...`.
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GO          ?= go
LDFLAGS     := -s -w -X main.version=$(VERSION)
BUILD_FLAGS := -trimpath -buildvcs=false

# Install layout. PREFIX moves the whole tree (~/.local for a user-only install)
# and DESTDIR stages it for packaging; neither is ever assumed to be writable,
# so `make install` prints the sudo hint instead of escalating on its own.
PREFIX      ?= /usr/local
BINDIR      ?= $(PREFIX)/bin
INSTALL_DIR := $(DESTDIR)$(BINDIR)

.PHONY: all build run dev test vet fmt clean install uninstall vendor

all: build

build:
	CGO_ENABLED=0 $(GO) build $(BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o $(BINARY) .

run: build
	./$(BINARY)

dev:
	CGO_ENABLED=0 $(GO) run . --no-browser

test:
	CGO_ENABLED=0 $(GO) test ./...

vet:
	CGO_ENABLED=0 $(GO) vet ./...

fmt:
	$(GO) fmt ./...

# `sudo make install` inherits sudo's secure_path, which normally has no Go, so
# building there fails with "go: not found" — and a build as root would leave
# root-owned artifacts in the tree. The dependency on `build` therefore only
# applies to a non-root invocation: as root the recipe installs the binary you
# already built as yourself. Neither target escalates privileges on its own.
ifneq ($(shell id -u 2>/dev/null),0)
INSTALL_DEPS := build
SUDO_HINT    := sudo
else
INSTALL_DEPS :=
SUDO_HINT    :=
endif
PREFIX_HINT := $(if $(filter-out /usr/local,$(PREFIX)), PREFIX=$(PREFIX))
# Printed whenever the destination is not writable. Empty SUDO_HINT means we are
# already root, so the failure is a real problem with the path, not privileges.
RETRY_HINT  := $(if $(SUDO_HINT),retry with: $(SUDO_HINT) make install$(PREFIX_HINT),$(INSTALL_DIR) is not writable even as root; pick another PREFIX)

# Install the binary built by `make build` instead of recompiling through
# `go install`: the destination is a fixed absolute path that a systemd unit can
# point at, and the version described by `--version` is the one just tested.
install: $(INSTALL_DEPS)
	@test -x "$(BINARY)" || { \
		echo "error: $(BINARY) is missing; run 'make build' as your user first" >&2; \
		exit 1; \
	}
	@if [ ! -d "$(INSTALL_DIR)" ]; then \
		install -d "$(INSTALL_DIR)" 2>/dev/null || { \
			echo "error: cannot create $(INSTALL_DIR)" >&2; \
			echo "       $(RETRY_HINT)" >&2; \
			exit 1; \
		}; \
	fi
# The write check runs before any `install -d`: on an existing directory that
# command rewrites its mode, which would hide a destination we cannot write to
# and turn the failure into a raw "Permission denied" from the copy below.
	@if [ -e "$(INSTALL_DIR)/$(BINARY)" ]; then test -w "$(INSTALL_DIR)/$(BINARY)"; \
		else test -w "$(INSTALL_DIR)"; fi || { \
		echo "error: no write permission on $(INSTALL_DIR)/$(BINARY)" >&2; \
		echo "       $(RETRY_HINT)" >&2; \
		exit 1; \
	}
	install -m 0755 $(BINARY) "$(INSTALL_DIR)/$(BINARY)"
	@echo "installed $(INSTALL_DIR)/$(BINARY)"

install-service:
	scripts/service.sh install

uninstall:
	@rm -f "$(INSTALL_DIR)/$(BINARY)" 2>/dev/null || { \
		echo "error: cannot remove $(INSTALL_DIR)/$(BINARY)" >&2; \
		echo "       retry with: sudo make uninstall$(if $(filter-out /usr/local,$(PREFIX)), PREFIX=$(PREFIX))" >&2; \
		exit 1; \
	}
	@echo "removed $(INSTALL_DIR)/$(BINARY)"

clean:
	rm -f $(BINARY)

# Re-download the pinned frontend libraries under web/vendor. Only needed when
# bumping a version in scripts/vendor.sh; the files are committed for offline
# builds.
vendor:
	./scripts/vendor.sh

merge:
	git checkout main && git merge dev && git checkout dev
