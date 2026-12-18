## GitOps Promoter, spec-first: specs/ is the source of truth, conformance/ checks it, implementations/ satisfy it.
SHELL := /usr/bin/env bash -o pipefail
.SHELLFLAGS := -ec

ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))
LOCALBIN := $(ROOT)/bin
GOOS ?= $(shell go env GOOS)
GOARCH ?= $(shell go env GOARCH)

## Tool versions
ENVTEST_K8S_VERSION ?= 1.37.0
ENVTEST_VERSION ?= release-0.25
KUSTOMIZE_VERSION ?= v5.8.3
CONTROLLER_TOOLS_VERSION ?= v0.23.0

ENVTEST := $(LOCALBIN)/setup-envtest-$(ENVTEST_VERSION)
KUSTOMIZE := $(LOCALBIN)/kustomize-$(KUSTOMIZE_VERSION)
CONTROLLER_GEN := $(LOCALBIN)/controller-gen-$(CONTROLLER_TOOLS_VERSION)

IMPLS := go rust
IMG_REPO ?= ghcr.io/zachaller/gitops-promoter-spec-dev
VERSION ?= dev
CONFORMANCE_PROCS ?= 2

.PHONY: help
help: ## Show the targets.
	@awk 'BEGIN {FS = ":.*##"} /^[a-zA-Z0-9_%-]+:.*##/ {printf "  \033[36m%-26s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

##@ Specs

.PHONY: check-specs
check-specs: ## Lint the specs (rule IDs defined once, every cited rule exists) and generated files.
	python3 hack/check-specs.py
	python3 hack/gen-rust-schemas.py --check

.PHONY: generate
generate: controller-gen ## Regenerate code derived from the CRDs (Go deepcopy, Rust schemas).
	cd implementations/go && $(CONTROLLER_GEN) object paths=./api/...
	cd conformance && $(CONTROLLER_GEN) object paths=./api/...
	python3 hack/gen-rust-schemas.py

##@ Implementations

.PHONY: build
build: $(addprefix build-,$(IMPLS)) ## Build every implementation.

.PHONY: build-go
build-go: ## Build implementations/go/bin/promoter.
	VERSION=$(VERSION) implementations/go/build.sh

.PHONY: build-rust
build-rust: ## Build implementations/rust/bin/promoter.
	PROMOTER_VERSION=$(VERSION) implementations/rust/build.sh

.PHONY: test
test: test-go test-rust test-conformance-module ## Unit tests of every implementation and of the suite's own packages.

.PHONY: test-go
test-go: ## Unit tests of the Go implementation.
	cd implementations/go && go test ./...

.PHONY: test-rust
test-rust: ## Unit tests of the Rust implementation.
	cd implementations/rust && cargo test --locked

.PHONY: test-conformance-module
test-conformance-module: ## Build and vet the conformance module (the suite itself runs with `make conformance-*`).
	cd conformance && go build ./... && go vet ./...

.PHONY: lint
lint: lint-go lint-rust ## Format and lint checks.

.PHONY: lint-go
lint-go: ## gofmt and go vet for both Go modules.
	@out="$$(gofmt -l conformance implementations/go)"; if [[ -n "$$out" ]]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	cd implementations/go && go vet ./...
	cd conformance && go vet ./...

.PHONY: lint-rust
lint-rust: ## rustfmt and clippy for the Rust implementation.
	cd implementations/rust && cargo fmt --check && cargo clippy --locked --all-targets

.PHONY: fmt
fmt: ## Format all code.
	gofmt -w conformance implementations/go
	cd implementations/rust && cargo fmt

##@ Conformance

.PHONY: envtest
envtest: $(ENVTEST) ## Download etcd and kube-apiserver for the suite into bin/k8s.
	$(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path

.PHONY: scm-server
scm-server: ## Build bin/scm-server, the fake SCM the suite uses.
	cd conformance && go build -o $(LOCALBIN)/scm-server ./cmd/scm-server

.PHONY: devcluster
devcluster: envtest scm-server ## Start the suite's environment (3 API servers + SCM server) to develop against.
	cd conformance && go build -o $(LOCALBIN)/devcluster ./cmd/devcluster
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" \
	  $(LOCALBIN)/devcluster -scm-server $(LOCALBIN)/scm-server $(DEVCLUSTER_ARGS)

conformance-%: envtest build-% ## Run the conformance suite against an implementation (conformance-go, conformance-rust). GINKGO_ARGS=--focus=...
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" \
	CONFORMANCE_PROCS=$(CONFORMANCE_PROCS) conformance/run.sh implementations/$*/run.sh $(GINKGO_ARGS)

.PHONY: conformance
conformance: envtest ## Run the suite against any program: make conformance IMPL='<command>'.
	@[[ -n "$(IMPL)" ]] || { echo "set IMPL='<command that starts the controller>'"; exit 1; }
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" \
	CONFORMANCE_PROCS=$(CONFORMANCE_PROCS) conformance/run.sh '$(IMPL)' $(GINKGO_ARGS)

##@ Images and manifests

image-%: ## Build the container image of an implementation for this machine (image-go, image-rust).
	$(MAKE) build-$*
	mkdir -p build/bin
	cp implementations/$*/bin/promoter build/bin/promoter-linux-$(GOARCH)
	docker build --build-arg TARGETARCH=$(GOARCH) -t $(IMG_REPO)/promoter-$*:$(VERSION) -f build/Dockerfile build

.PHONY: manifests
manifests: kustomize ## Render dist/crds.yaml and dist/install-<impl>.yaml for every implementation (image tag = VERSION).
	mkdir -p dist
	$(KUSTOMIZE) build specs/crds > dist/crds.yaml
	for impl in $(IMPLS); do \
	  tmp="$$(mktemp -d)"; cp -r deploy specs "$$tmp/"; \
	  (cd "$$tmp/deploy/overlays/$$impl" && $(KUSTOMIZE) edit set image promoter=$(IMG_REPO)/promoter-$$impl:$(VERSION)); \
	  $(KUSTOMIZE) build "$$tmp/deploy/overlays/$$impl" > dist/install-$$impl.yaml; rm -rf "$$tmp"; \
	done

kind-smoke-%: kustomize ## Install an image built by image-<impl> into a kind cluster and wait until it is ready.
	hack/kind-smoke.sh $* $(IMG_REPO)/promoter-$*:$(VERSION) $(KUSTOMIZE)

##@ Tools

$(LOCALBIN):
	mkdir -p $(LOCALBIN)

.PHONY: kustomize controller-gen
kustomize: $(KUSTOMIZE)
controller-gen: $(CONTROLLER_GEN)
$(ENVTEST): | $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))
$(KUSTOMIZE): | $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))
$(CONTROLLER_GEN): | $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

# go-install-tool installs package $(2)@$(3) as $(1).
define go-install-tool
@[ -f "$(1)" ] || { \
  set -e; package=$(2)@$(3); echo "Downloading $${package}"; \
  rm -f $(1); GOBIN=$(LOCALBIN) go install $${package}; \
  mv $(LOCALBIN)/$$(basename "$$(echo "$(2)" | sed 's#/v[0-9]*$$##')") $(1); \
}
endef
