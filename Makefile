# SPDX-License-Identifier: GPL-3.0-or-later

GO      ?= go
IMAGE   ?= ghcr.io/shirzady1934/kubectl-throttle-probe
# Release builds: the version, and the probe image the plugin runs by default
# (ref@sha256:…; make dist also writes it into dist/install.yaml).
VERSION     ?= dev
PROBE_IMAGE ?=
LDFLAGS := -X main.version=$(VERSION)
ifneq ($(PROBE_IMAGE),)
LDFLAGS += -X github.com/shirzady1934/kubectl-throttle/internal/jobspec.DefaultImage=$(PROBE_IMAGE)
endif
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64

.PHONY: all generate build test vet loadcheck image dist clean

all: vet test build

# Regenerate the eBPF object and Go bindings (needs clang ≥ 14).
generate:
	$(GO) generate ./internal/bpfobj

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/kubectl-throttle ./cmd/kubectl-throttle
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/probe ./cmd/probe

test:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

# Loads and attaches the probe on this machine's kernel (needs root or a
# privileged container): the verifier check of the kernel matrix.
loadcheck:
	CGO_ENABLED=0 $(GO) build -o bin/loadcheck ./hack/loadcheck
	sudo bin/loadcheck

# A local probe image for testing (loaded into docker, never pushed).
# Released images come only from the release workflow, which signs them.
image:
	docker buildx build --platform linux/amd64 -t $(IMAGE):$(VERSION) --load .

# The release files in dist/: a CLI archive per platform (the binary built
# with PROBE_IMAGE as its default, LICENSE, README.md), install.yaml allowing
# PROBE_IMAGE, rbac.yaml, SHA256SUMS, and the Krew manifest throttle.yaml.
dist:
	@case "$(PROBE_IMAGE)" in *@sha256:0000000000000000000000000000000000000000000000000000000000000000) \
		echo "PROBE_IMAGE is the placeholder, not a released image" >&2; exit 1;; *@sha256:*) ;; \
		*) echo "PROBE_IMAGE must be ref@sha256:..." >&2; exit 1;; esac
	@case "$(VERSION)" in v[0-9]*.[0-9]*.[0-9]*) ;; *) echo "VERSION must be vX.Y.Z" >&2; exit 1;; esac
	rm -rf dist
	mkdir -p dist/stage
	set -e; for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; [ $$os = windows ] && ext=.exe; \
		name=kubectl-throttle_$(VERSION)_$${os}_$${arch}; mkdir -p dist/stage/$$name; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -ldflags "-s -w $(LDFLAGS)" \
			-o dist/stage/$$name/kubectl-throttle$$ext ./cmd/kubectl-throttle; \
		cp LICENSE README.md dist/stage/$$name/; \
		tar -C dist/stage -czf dist/$$name.tar.gz $$name; \
	done
	rm -rf dist/stage
	$(GO) run ./hack/installyaml -version $(VERSION) -image $(PROBE_IMAGE) > dist/install.yaml
	cp deploy/rbac.yaml dist/
	@# SHA256SUMS is written twice: first for the archives, which the Krew
	@# manifest is made from, then again to cover the manifest as well. Each
	@# time the file list is taken before SHA256SUMS is written, so it never
	@# lists itself.
	cd dist && files=$$(ls) && if command -v sha256sum >/dev/null; then sha256sum $$files; \
		else shasum -a 256 $$files; fi > SHA256SUMS
	$(GO) run ./hack/krewmanifest -version $(VERSION) -sums dist/SHA256SUMS > dist/throttle.yaml
	cd dist && files=$$(ls | grep -vx SHA256SUMS) && if command -v sha256sum >/dev/null; then sha256sum $$files; \
		else shasum -a 256 $$files; fi > SHA256SUMS

clean:
	rm -rf bin dist
