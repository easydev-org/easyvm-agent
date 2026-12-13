GO      ?= go
OUT     ?= easyvm-agent
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

# THE TARGETS THE AGENT SHIPS FOR. One static binary each (CGO_ENABLED=0, no libc, no dependencies).
#
#   linux amd64/arm64   also runs on android/BlissOS (a Linux kernel), so android needs no separate
#                       build - it is the linux binary.
#   windows amd64/arm64
#   darwin  amd64/arm64 macOS
#   freebsd, netbsd, openbsd, dragonfly, solaris, illumos  amd64  the BSD/Solaris/illumos appliances.
#   dragonfly is a distinct GOOS (DragonFly ELF osabi, not FreeBSD) - the freebsd binary will NOT run
#   on it ("ELF binary type 9 not known"), so it needs its own build.
#   illumos is likewise a distinct GOOS from solaris (different ELF/libc linkage) - the solaris binary
#   is not a safe stand-in, so illumos gets its own build.
PLATFORMS := \
	linux/amd64 linux/arm64 \
	windows/amd64 windows/arm64 \
	darwin/amd64 darwin/arm64 \
	freebsd/amd64 netbsd/amd64 openbsd/amd64 dragonfly/amd64 solaris/amd64 illumos/amd64

.PHONY: all build dist clean

all: build
build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(OUT) .

# dist: every platform, named easyvm-agent-<os>-<arch>[.exe]
dist:
	@mkdir -p dist
	@set -e; for p in $(PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; \
	  ext=""; [ "$$os" = windows ] && ext=".exe"; \
	  echo "building $$os/$$arch"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath \
	    -ldflags "$(LDFLAGS)" -o dist/easyvm-agent-$$os-$$arch$$ext . ; \
	done
	@ls -l dist

clean:
	rm -rf $(OUT) dist