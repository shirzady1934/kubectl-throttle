# SPDX-License-Identifier: GPL-3.0-or-later

GO      ?= go
IMAGE   ?= ghcr.io/shirzady1934/kubectl-throttle-probe
VERSION ?= dev

.PHONY: all generate build test vet loadcheck image clean

all: vet test build

# Regenerate the eBPF object and Go bindings (needs clang ≥ 14).
generate:
	$(GO) generate ./internal/bpfobj

build:
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/kubectl-throttle ./cmd/kubectl-throttle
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
# Released images come only from the release-probe workflow, which signs
# them; see docs/design.md, Release and versioning.
image:
	docker buildx build --platform linux/amd64 -t $(IMAGE):$(VERSION) --load .

clean:
	rm -rf bin
