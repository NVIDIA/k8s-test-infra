# Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#     http://www.apache.org/licenses/LICENSE-2.0
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

SHELL := /usr/bin/env bash
.SHELLFLAGS := -o pipefail -ec

GO_CMD ?= go

BIN_DIR=$(PWD)/tmp/bin
ADDLICENSE ?= $(BIN_DIR)/addlicense
ADDLICENSE_VERSION ?= v1.2.0

# Keep the check focused on source files. Generated manifests, documentation,
# dependency metadata, and vendored code use their own licensing conventions.
# The setup-dgxc-goproxy kit is vendored verbatim and digest-pinned.
LICENSE_FILES = git ls-files -- '*.go' '*.sh' '*.tiltfile' 'Tiltfile' '*.real' \
	'**/Makefile' 'Makefile' '**/Dockerfile' '**/Dockerfile.*' '*.Dockerfile' 'Dockerfile*' \
	':(exclude)vendor' ':(exclude)licenses' ':(exclude)dist' ':(exclude)tmp' \
	':(exclude).github/actions/setup-dgxc-goproxy'

VERSION := 0.0.1

VERSION_PACKAGE := github.com/NVIDIA/k8s-test-infra/internal/version
COMMIT ?= $(shell git describe --dirty --long --always --abbrev=15 2>/dev/null || echo unknown)
BUILD_DATE ?= $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")

LDFLAGS_COMMON := "-X $(VERSION_PACKAGE).Version=$(VERSION) -X $(VERSION_PACKAGE).GitCommit=$(COMMIT) -X $(VERSION_PACKAGE).BuildDate=$(BUILD_DATE)"

IMAGE_REGISTRY ?= ghcr.io/nvidia
IMAGE_TAG_NAME ?= $(VERSION)
IMAGE_NAME := k8s-test-infra
IMAGE_REPO := $(IMAGE_REGISTRY)/$(IMAGE_NAME)
IMAGE_TAG := $(IMAGE_REPO):$(IMAGE_TAG_NAME)

# Mokka control-plane publication inputs. The image repository and newline-
# delimited tags are intentionally required at runtime: publishing must never
# fall back to a developer-oriented image name. Labels are newline-delimited
# too, matching docker/metadata-action output without shell word splitting.
MOKKA_CONTROL_PLANE_IMAGE ?=
MOKKA_CONTROL_PLANE_TAGS ?=
MOKKA_CONTROL_PLANE_LABELS ?=
MOKKA_CONTROL_PLANE_CONTEXT ?= .
MOKKA_CONTROL_PLANE_DOCKERFILE ?= deployments/control-plane/Dockerfile
MOKKA_CONTROL_PLANE_PLATFORMS ?= linux/amd64,linux/arm64
MOKKA_CONTROL_PLANE_CACHE_FROM ?=
MOKKA_CONTROL_PLANE_CACHE_TO ?=
MOKKA_CONTROL_PLANE_GOPROXY ?=
MOKKA_CONTROL_PLANE_GOAUTH_FILE ?=
MOKKA_CONTROL_PLANE_DIGEST_FILE ?= dist/mokka-control-plane.digest
MOKKA_CONTROL_PLANE_SBOM_FILE ?= dist/mokka-control-plane.spdx.json
MOKKA_CONTROL_PLANE_DOCKER ?= docker
MOKKA_CONTROL_PLANE_SYFT ?= syft
MOKKA_CONTROL_PLANE_COSIGN ?= cosign

export MOKKA_CONTROL_PLANE_IMAGE MOKKA_CONTROL_PLANE_TAGS MOKKA_CONTROL_PLANE_LABELS
export MOKKA_CONTROL_PLANE_CONTEXT MOKKA_CONTROL_PLANE_DOCKERFILE MOKKA_CONTROL_PLANE_PLATFORMS
export MOKKA_CONTROL_PLANE_CACHE_FROM MOKKA_CONTROL_PLANE_CACHE_TO
export MOKKA_CONTROL_PLANE_GOPROXY MOKKA_CONTROL_PLANE_GOAUTH_FILE
export MOKKA_CONTROL_PLANE_DIGEST_FILE MOKKA_CONTROL_PLANE_SBOM_FILE
export MOKKA_CONTROL_PLANE_DOCKER MOKKA_CONTROL_PLANE_SYFT MOKKA_CONTROL_PLANE_COSIGN

PROJECT_DIR := $(shell dirname $(abspath $(lastword $(MAKEFILE_LIST))))

BIN_DIR := $(PROJECT_DIR)/tmp/bin
GOBIN := $(BIN_DIR)
# Runs a module download again when the Go proxy answers 5xx or the download
# breaks off; see the script.
RETRY_GO_FETCH := $(PROJECT_DIR)/hack/retry-go-fetch.sh

export GOBIN

.PHONY: help
help:
	@echo "🛠️ Dev Commands\n"
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-30s\033[0m %s\n", $$1, $$2}'

.PHONY: test-kwok-contract kwok-scale kwok-scale-matrix
test-kwok-contract:
	$(GO_CMD) test -race ./tests/kwok/...

# Explicit opt-in: this owns a Docker-backed KWOK cluster and can consume
# substantial host resources at the larger tiers. It is not part of unit CI.
KWOK_NODE_COUNT ?= 200
KWOK_MATRIX ?= 1000 10000 25000 50000 100000
kwok-scale:
	@test "$(KWOK_SCALE)" = 1 || { echo "set KWOK_SCALE=1 to run the opt-in KWOK POC"; exit 2; }
	KWOK_NODE_COUNT=$(KWOK_NODE_COUNT) ./tests/kwok/run.sh

kwok-scale-matrix:
	@test "$(KWOK_SCALE)" = 1 || { echo "set KWOK_SCALE=1 to run the opt-in KWOK POC"; exit 2; }
	@for count in $(KWOK_MATRIX); do \
		KWOK_NODE_COUNT=$$count KWOK_CLUSTER_NAME=mokka-controller-kwok-$$count ./tests/kwok/run.sh || exit; \
	done

CONTROLLER_GEN_VERSION ?= v0.20.1
# CI installs this exact version too (see .github/workflows/golang.yaml), so a
# new golangci-lint release cannot fail the check job on code nobody changed.
GOLANGCI_LINT_VERSION ?= v2.14.0

.PHONY: print-golangci-lint-version
print-golangci-lint-version:
	@echo $(GOLANGCI_LINT_VERSION)

# The installs run in parallel. A bare `wait` returns 0 whatever the jobs did,
# so each one is waited on and a failed install fails the target here, not as
# a missing binary later. pipefail is set here too because make 3.81 (macOS)
# ignores .SHELLFLAGS, and `curl | sh` would otherwise hide a failed download.
.PHONY: tools
tools: ## Install static checkers & other binaries
	@echo "🚚 Downloading tools.."
	@mkdir -p $(GOBIN)
	@set -o pipefail; pids=(); \
	{ $(BIN_DIR)/golangci-lint version 2>/dev/null | grep -q " $(GOLANGCI_LINT_VERSION:v%=%) " || curl -sSfL https://golangci-lint.run/install.sh | sh -s -- -b $(BIN_DIR) $(GOLANGCI_LINT_VERSION); } & pids+=($$!); \
	{ test -x $(BIN_DIR)/govulncheck || $(RETRY_GO_FETCH) go install golang.org/x/vuln/cmd/govulncheck@latest; } & pids+=($$!); \
	{ test -x $(BIN_DIR)/controller-gen || $(RETRY_GO_FETCH) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION); } & pids+=($$!); \
	status=0; \
	for pid in "$${pids[@]}"; do wait "$$pid" || status=$$?; done; \
	exit $$status

.PHONY: lint
lint: tools gen-check ## Lint the source code
	@echo "🧹 Tidying go.mod.."
	@go mod tidy
	@git diff --exit-code -- go.mod go.sum || { \
		echo "ERROR: go.mod / go.sum are out of sync. Run 'make lint-fix' and commit the result."; \
		exit 1; }
	@echo "🧹 Checking that no vendor directory has reappeared.."
	@found=$$(find . -type d -name vendor -not -path "./tmp/*"); \
	if [ -n "$$found" ]; then \
		echo "ERROR: dependencies resolve through the Go proxy; a vendor directory switches every build back to vendor mode silently:"; \
		echo "$$found"; \
		exit 1; \
	fi
	@echo "🛡️ Verifying the vendored Go proxy action.."
	@./hack/check-depproxy-kit.sh
	@echo "Checking docs/tools against cmd/.."
	@./hack/check-docs-tools-sync.sh
# Documentation links are checked here rather than in `make docs` because the
# Pages workflow only triggers on docs/**, so every README outside it — where
# these links actually rot — would get no coverage. `make lint` runs on every PR.
	@echo "🔗 Checking documentation links.."
	@./hack/check-doc-links.sh
	@echo "🧹 Vetting.."
	@go vet ./...
	@echo "🧹 GoCI Lint.."
	@$(BIN_DIR)/golangci-lint run ./...
	@echo "🛡️ govulncheck.."
	@$(BIN_DIR)/govulncheck -tags=e2e,integration ./...

.PHONY: lint-fix
lint-fix: tools gen ## Same checks as `lint`, but auto-fix what can be fixed; report the rest
	@echo "🔧 Tidying go.mod.."
	@go mod tidy
	@echo "🔧 golangci-lint --fix.."
	@$(BIN_DIR)/golangci-lint run --fix ./...
	@echo "🧹 Vetting.."
	@go vet ./...
	@echo "🛡️ govulncheck.."
	@$(BIN_DIR)/govulncheck -tags=e2e,integration ./...

.PHONY: deps-verify
deps-verify: ## Re-download every module into a throwaway cache and re-verify it against go.sum
	@echo "🛡️ Verifying modules against go.sum.."
	@cache=$$(mktemp -d); \
	GOMODCACHE="$$cache" GOFLAGS=-mod=readonly go mod download; \
	status=$$?; \
	GOMODCACHE="$$cache" go clean -modcache >/dev/null 2>&1 || true; \
	exit $$status

CRDS_OUT     := deployments/mokka-crds/helm/mokka-crds/templates
CRD_DOCS_OUT := docs/crd-reference.md
API_PKG_PATH := ./api/...
# The bridge generator reads go-nvml's nvml.go and nvml.h. Their module cache path
# is version-stamped, so resolve it here instead of hardcoding the pinned version.
GO_NVML_MOD  := github.com/NVIDIA/go-nvml
MOKKA_CODEGEN := ./hack/update-mokka-codegen.sh
# controller-gen's pattern for a resource.Quantity admits any number as the
# exponent. But Go can't read a fraction there ("1e1.5"), and while one object has
# such a quantity, typed clients can't list any object of that kind. Go can read
# "1e-99999999", but needs tens of seconds. Two digits are enough, since the
# largest quantity is 2^63-1.
QUANTITY_PATTERN := ^(\+|-)?(([0-9]+(\.[0-9]*)?)|(\.[0-9]+))(([KMGTPE]i)|[numkMGTPE]|([eE](\+|-)?[0-9]{1,2}))?$$

.PHONY: gen
gen: tools crd-docs ## Generate machine-controlled code and the Control Plane API reference
	@echo "Generating NVML Bridge.."
	@$(RETRY_GO_FETCH) go mod download $(GO_NVML_MOD)
	@GO_NVML_DIR=$$(go list -m -f '{{.Dir}}' $(GO_NVML_MOD)) go generate ./pkg/gpu/mocknvml/bridge/...
	@echo "Generating deepcopy for $(API_PKG_PATH).."
	@$(BIN_DIR)/controller-gen object:headerFile=hack/boilerplate.go.txt paths="$(API_PKG_PATH)"
	@echo "Generating CRD manifests into $(CRDS_OUT).."
	@mkdir -p $(CRDS_OUT)
	@$(BIN_DIR)/controller-gen crd:allowDangerousTypes=true \
		paths="$(API_PKG_PATH)" \
		output:crd:artifacts:config=$(CRDS_OUT)
	@QUANTITY_PATTERN='$(QUANTITY_PATTERN)' perl -pi -e 's/^ +pattern: \K.*\[eE\].*/$$ENV{QUANTITY_PATTERN}/' $(CRDS_OUT)/mokka.nvidia.com_*.yaml
	@echo "Generating Mokka clients, listers, and informers.."
	@$(MOKKA_CODEGEN)

.PHONY: gen-check
gen-check: gen ## Check whether all generated files are up to date
	@git diff --quiet HEAD -- \
		./pkg/gpu/mocknvml/bridge/ \
		./api/ \
		./pkg/generated/ \
		$(CRDS_OUT) \
		$(CRD_DOCS_OUT) || { \
		echo "ERROR: generated files are out of date. Run 'make gen' and commit the result."; \
		git diff -- ./api/ $(CRDS_OUT) $(CRD_DOCS_OUT); \
		exit 1; }

DIST_DIR ?= dist

.PHONY: build-mokka-kwok
build-mokka-kwok: ## Build Linux binaries for the multi-platform KWOK data-plane image
	@for arch in amd64 arm64; do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch $(GO_CMD) build -trimpath -o dist/kwok/linux/$$arch/mokka-kwok ./cmd/mokka-kwok || exit 1; \
	done

.PHONY: build
build: ## Build all CLIs
	@rm -rf $(DIST_DIR)
	@mkdir -p $(DIST_DIR)
	@echo "Building CLI.."
	@for pkg in $$(find ./cmd -type f -name main.go -exec dirname {} \; | sort -u); do \
	    name=$$(basename $$pkg); \
	    parent=$$(basename $$(dirname $$pkg)); \
	    if [ "$$parent" != "cmd" ]; then name=$$parent-$$name; fi; \
	    echo "🔨 $$name"; \
	    if [ "$$name" = "mokka-kubelet-helper" ] || [ "$$name" = "mokka-procfs-hook" ]; then \
	        CGO_ENABLED=0 $(GO_CMD) build -o $(DIST_DIR)/$$name $$pkg || exit 1; \
	    else \
	        $(GO_CMD) build -o $(DIST_DIR)/$$name $$pkg || exit 1; \
	    fi; \
	done
	@echo "Building Golang shims.."
	@for pkg in $$(find ./shims -type f -name main.go -exec dirname {} \; | sort -u); do \
	    name=$$(basename $$pkg); \
	    echo "🔨 $$name"; \
	    $(GO_CMD) build -o $(DIST_DIR)/$$name $$pkg || exit 1; \
	done

build-mockfs: ## Build mockfs
	@make -C shims/libmockfs

# Builds one platform for the local daemon; the multi-platform release image comes
# from .github/workflows/nvml-mock-publish.yaml. Unset, MOKKA_IMAGE_PLATFORM leaves
# Docker to use its daemon's platform. The default ref is E2E_IMAGE's default
# (tests/e2e/go/framework/config/config.go), so a built image is what `make e2e` expects.
MOKKA_IMAGE ?= nvml-mock:e2e
MOKKA_IMAGE_PLATFORM ?=
ifdef MOKKA_IMAGE_GOAUTH_FILE
MOKKA_IMAGE_PROXY_ARGS := --build-arg GOPROXY --secret "id=goauth,src=$(MOKKA_IMAGE_GOAUTH_FILE)"
endif

.PHONY: mokka-image
mokka-image: ## Build the main Mokka image (node daemon and mock libraries): make mokka-image [MOKKA_IMAGE=repo:tag] [MOKKA_IMAGE_PLATFORM=linux/amd64]
	docker build $(if $(MOKKA_IMAGE_PLATFORM),--platform "$(MOKKA_IMAGE_PLATFORM)") \
		--file deployments/nvml-mock/Dockerfile \
		$(MOKKA_IMAGE_PROXY_ARGS) \
		--tag "$(MOKKA_IMAGE)" \
		.

# The e2e tools image: the image above plus the tools the e2e runs on a node,
# such as rdma_topo (the Dockerfile's e2e-tools stage), so a run downloads none
# of them. Never published. The default ref is E2E_TOOLS_IMAGE's default
# (tests/e2e/go/framework/config/config.go), and the target loads it into the
# Kind cluster, so `make e2e` finds it there.
E2E_TOOLS_IMAGE ?= mokka-e2e-tools:dev

.PHONY: e2e-tools-image
e2e-tools-image: ## Build the e2e tools image and load it into the Kind cluster: make e2e-tools-image [E2E_TOOLS_IMAGE=repo:tag] [KIND_CLUSTER_NAME=mokka]
	docker build $(if $(MOKKA_IMAGE_PLATFORM),--platform "$(MOKKA_IMAGE_PLATFORM)") \
		--file deployments/nvml-mock/Dockerfile --target e2e-tools \
		$(MOKKA_IMAGE_PROXY_ARGS) \
		--tag "$(E2E_TOOLS_IMAGE)" \
		.
	kind load docker-image "$(E2E_TOOLS_IMAGE)" --name "$(KIND_CLUSTER_NAME)"

.PHONY: nvidia-smi-smoke
nvidia-smi-smoke: ## Run every nvidia-smi the image bundles against its mock NVML, no cluster: make nvidia-smi-smoke [MOKKA_IMAGE=repo:tag]
	./hack/nvidia-smi-smoke.sh "$(MOKKA_IMAGE)"

.PHONY: mokka-control-plane-publish mokka-control-plane-image-push
.PHONY: mokka-control-plane-image-sign mokka-control-plane-image-sbom
.PHONY: mokka-control-plane-image-attest

# Keep the four operations independently runnable so a local release can be
# resumed from an already-pushed digest. The aggregate target deliberately
# sequences recursive makes even under `make -j`: attestation must never race
# the digest, signature, or SBOM it binds together.
mokka-control-plane-publish: ## Build, push, sign, generate an SPDX SBOM, and attest the Mokka control-plane image
	+@$(MAKE) mokka-control-plane-image-push
	+@$(MAKE) mokka-control-plane-image-sign
	+@$(MAKE) mokka-control-plane-image-sbom
	+@$(MAKE) mokka-control-plane-image-attest

mokka-control-plane-image-push: ## Build and push the multi-platform Mokka control-plane image, recording its digest
	@set -eu; \
	image="$${MOKKA_CONTROL_PLANE_IMAGE:-}"; \
	tags="$${MOKKA_CONTROL_PLANE_TAGS:-}"; \
	labels="$${MOKKA_CONTROL_PLANE_LABELS:-}"; \
	context="$${MOKKA_CONTROL_PLANE_CONTEXT:-}"; \
	dockerfile="$${MOKKA_CONTROL_PLANE_DOCKERFILE:-}"; \
	platforms="$${MOKKA_CONTROL_PLANE_PLATFORMS:-}"; \
	digest_file="$${MOKKA_CONTROL_PLANE_DIGEST_FILE:-}"; \
	docker_cmd="$${MOKKA_CONTROL_PLANE_DOCKER:-}"; \
	goproxy="$${MOKKA_CONTROL_PLANE_GOPROXY:-}"; \
	goauth_file="$${MOKKA_CONTROL_PLANE_GOAUTH_FILE:-}"; \
	if [[ -z "$$image" || -z "$$tags" || -z "$$context" || -z "$$dockerfile" || -z "$$platforms" || -z "$$digest_file" || -z "$$docker_cmd" ]]; then \
		echo "ERROR: MOKKA_CONTROL_PLANE_IMAGE, MOKKA_CONTROL_PLANE_TAGS, MOKKA_CONTROL_PLANE_CONTEXT, MOKKA_CONTROL_PLANE_DOCKERFILE, MOKKA_CONTROL_PLANE_PLATFORMS, MOKKA_CONTROL_PLANE_DIGEST_FILE, and MOKKA_CONTROL_PLANE_DOCKER are required." >&2; \
		exit 2; \
	fi; \
	image_name="$${image##*/}"; \
	if [[ "$$image" == *"@"* || "$$image_name" == *":"* || "$$image" =~ [[:space:]] ]]; then \
		echo "ERROR: MOKKA_CONTROL_PLANE_IMAGE must be an untagged repository without whitespace: $$image" >&2; \
		exit 2; \
	fi; \
	command -v "$$docker_cmd" >/dev/null 2>&1 || { echo "ERROR: required buildx frontend not found: $$docker_cmd" >&2; exit 2; }; \
	build_args=(buildx build --file "$$dockerfile" --platform "$$platforms" --push); \
	if [[ -n "$$goproxy" ]]; then \
		build_args+=(--build-arg "GOPROXY=$$goproxy"); \
	fi; \
	if [[ -n "$$goauth_file" ]]; then \
		[[ -f "$$goauth_file" ]] || { echo "ERROR: Go proxy credential file not found: $$goauth_file" >&2; exit 2; }; \
		build_args+=(--secret "id=goauth,src=$$goauth_file"); \
	fi; \
	tag_count=0; \
	while IFS= read -r tag; do \
		[[ -z "$$tag" ]] && continue; \
		if [[ "$$tag" != "$$image":* || "$$tag" =~ [[:space:]] ]]; then \
			echo "ERROR: every MOKKA_CONTROL_PLANE_TAGS entry must tag $$image without whitespace: $$tag" >&2; \
			exit 2; \
		fi; \
		build_args+=(--tag "$$tag"); \
		tag_count=$$((tag_count + 1)); \
	done <<< "$$tags"; \
	if [[ $$tag_count -eq 0 ]]; then \
		echo "ERROR: MOKKA_CONTROL_PLANE_TAGS must contain at least one non-empty tag." >&2; \
		exit 2; \
	fi; \
	while IFS= read -r label; do \
		[[ -z "$$label" ]] && continue; \
		build_args+=(--label "$$label"); \
	done <<< "$$labels"; \
	if [[ -n "$${MOKKA_CONTROL_PLANE_CACHE_FROM:-}" ]]; then \
		build_args+=(--cache-from "$$MOKKA_CONTROL_PLANE_CACHE_FROM"); \
	fi; \
	if [[ -n "$${MOKKA_CONTROL_PLANE_CACHE_TO:-}" ]]; then \
		build_args+=(--cache-to "$$MOKKA_CONTROL_PLANE_CACHE_TO"); \
	fi; \
	mkdir -p "$$(dirname "$$digest_file")"; \
	digest_tmp_dir="$$(mktemp -d "$$digest_file.tmp.XXXXXX")"; \
	digest_tmp="$$digest_tmp_dir/digest"; \
	trap 'rm -f -- "$$digest_tmp"; rmdir "$$digest_tmp_dir" 2>/dev/null || true' EXIT; \
	build_args+=(--iidfile "$$digest_tmp"); \
	"$$docker_cmd" "$${build_args[@]}" "$$context"; \
	digest="$$(cat "$$digest_tmp")"; \
	digest_raw="$$(cat "$$digest_tmp"; printf x)"; \
	if [[ ! "$$digest" =~ ^sha256:[0-9a-f]{64}$$ ]] || { [[ "$$digest_raw" != "$${digest}x" ]] && [[ "$$digest_raw" != "$$digest"$$'\n'x ]]; }; then \
		echo "ERROR: buildx did not produce one immutable sha256 digest in $$digest_tmp" >&2; \
		exit 1; \
	fi; \
	mv "$$digest_tmp" "$$digest_file"; \
	rmdir "$$digest_tmp_dir"; \
	trap - EXIT; \
	echo "Published $$image@$$digest"

mokka-control-plane-image-sign: ## Sign the Mokka control-plane image named by the recorded digest
	@set -eu; \
	image="$${MOKKA_CONTROL_PLANE_IMAGE:-}"; \
	digest_file="$${MOKKA_CONTROL_PLANE_DIGEST_FILE:-}"; \
	cosign_cmd="$${MOKKA_CONTROL_PLANE_COSIGN:-}"; \
	if [[ -z "$$image" || -z "$$digest_file" || -z "$$cosign_cmd" ]]; then \
		echo "ERROR: MOKKA_CONTROL_PLANE_IMAGE, MOKKA_CONTROL_PLANE_DIGEST_FILE, and MOKKA_CONTROL_PLANE_COSIGN are required." >&2; \
		exit 2; \
	fi; \
	image_name="$${image##*/}"; \
	if [[ "$$image" == *"@"* || "$$image_name" == *":"* || "$$image" =~ [[:space:]] ]]; then \
		echo "ERROR: MOKKA_CONTROL_PLANE_IMAGE must be an untagged repository without whitespace: $$image" >&2; \
		exit 2; \
	fi; \
	command -v "$$cosign_cmd" >/dev/null 2>&1 || { echo "ERROR: required signing tool not found: $$cosign_cmd" >&2; exit 2; }; \
	[[ -f "$$digest_file" ]] || { echo "ERROR: digest file not found: $$digest_file" >&2; exit 2; }; \
	digest="$$(cat "$$digest_file")"; \
	digest_raw="$$(cat "$$digest_file"; printf x)"; \
	if [[ ! "$$digest" =~ ^sha256:[0-9a-f]{64}$$ ]] || { [[ "$$digest_raw" != "$${digest}x" ]] && [[ "$$digest_raw" != "$$digest"$$'\n'x ]]; }; then \
		echo "ERROR: $$digest_file must contain exactly one immutable sha256 digest." >&2; \
		exit 2; \
	fi; \
	"$$cosign_cmd" sign --yes "$$image@$$digest"

mokka-control-plane-image-sbom: ## Generate an SPDX JSON SBOM for each platform in the recorded Mokka control-plane image
	@set -eu; \
	image="$${MOKKA_CONTROL_PLANE_IMAGE:-}"; \
	platforms="$${MOKKA_CONTROL_PLANE_PLATFORMS:-}"; \
	digest_file="$${MOKKA_CONTROL_PLANE_DIGEST_FILE:-}"; \
	sbom_file="$${MOKKA_CONTROL_PLANE_SBOM_FILE:-}"; \
	docker_cmd="$${MOKKA_CONTROL_PLANE_DOCKER:-}"; \
	syft_cmd="$${MOKKA_CONTROL_PLANE_SYFT:-}"; \
	if [[ -z "$$image" || -z "$$platforms" || -z "$$digest_file" || -z "$$sbom_file" || -z "$$docker_cmd" || -z "$$syft_cmd" ]]; then \
		echo "ERROR: MOKKA_CONTROL_PLANE_IMAGE, MOKKA_CONTROL_PLANE_PLATFORMS, MOKKA_CONTROL_PLANE_DIGEST_FILE, MOKKA_CONTROL_PLANE_SBOM_FILE, MOKKA_CONTROL_PLANE_DOCKER, and MOKKA_CONTROL_PLANE_SYFT are required." >&2; \
		exit 2; \
	fi; \
	image_name="$${image##*/}"; \
	if [[ "$$image" == *"@"* || "$$image_name" == *":"* || "$$image" =~ [[:space:]] ]]; then \
		echo "ERROR: MOKKA_CONTROL_PLANE_IMAGE must be an untagged repository without whitespace: $$image" >&2; \
		exit 2; \
	fi; \
	command -v "$$docker_cmd" >/dev/null 2>&1 || { echo "ERROR: required buildx frontend not found: $$docker_cmd" >&2; exit 2; }; \
	command -v "$$syft_cmd" >/dev/null 2>&1 || { echo "ERROR: required SBOM tool not found: $$syft_cmd" >&2; exit 2; }; \
	[[ -f "$$digest_file" ]] || { echo "ERROR: digest file not found: $$digest_file" >&2; exit 2; }; \
	digest="$$(cat "$$digest_file")"; \
	digest_raw="$$(cat "$$digest_file"; printf x)"; \
	if [[ ! "$$digest" =~ ^sha256:[0-9a-f]{64}$$ ]] || { [[ "$$digest_raw" != "$${digest}x" ]] && [[ "$$digest_raw" != "$$digest"$$'\n'x ]]; }; then \
		echo "ERROR: $$digest_file must contain exactly one immutable sha256 digest." >&2; \
		exit 2; \
	fi; \
	mkdir -p "$$(dirname "$$sbom_file")"; \
	sbom_tmp_dir="$$(mktemp -d "$$sbom_file.tmp.XXXXXX")"; \
	manifest_file="$$sbom_tmp_dir/manifests"; \
	trap 'rm -rf -- "$$sbom_tmp_dir"' EXIT; \
	"$$docker_cmd" buildx imagetools inspect "$$image@$$digest" --format '{{range .Manifest.Manifests}}{{printf "%s/%s" .Platform.OS .Platform.Architecture}}{{with .Platform.Variant}}{{printf "/%s" .}}{{end}}{{printf " %s\n" .Digest}}{{end}}' > "$$manifest_file"; \
	IFS=',' read -r -a configured_platforms <<< "$$platforms"; \
	sbom_outputs=(); \
	sbom_destinations=(); \
	for platform in "$${configured_platforms[@]}"; do \
		child_digest="$$(awk -v platform="$$platform" '$$1 == platform || index($$1, platform "/") == 1 { print $$2 }' "$$manifest_file")"; \
		child_digest_raw="$$(awk -v platform="$$platform" '$$1 == platform || index($$1, platform "/") == 1 { print $$2 }' "$$manifest_file"; printf x)"; \
		if [[ ! "$$child_digest" =~ ^sha256:[0-9a-f]{64}$$ ]] || [[ "$$child_digest_raw" != "$$child_digest"$$'\n'x ]]; then \
			echo "ERROR: expected exactly one child manifest digest for $$platform in $$image@$$digest." >&2; \
			exit 1; \
		fi; \
		platform_key="$${platform//\//-}"; \
		sbom_tmp="$$sbom_tmp_dir/$$platform_key.spdx.json"; \
		platform_sbom="$$sbom_file.$$platform_key"; \
		"$$syft_cmd" "$$image@$$child_digest" --output "spdx-json=$$sbom_tmp"; \
		[[ -s "$$sbom_tmp" ]] || { echo "ERROR: syft did not produce a non-empty SPDX JSON SBOM for $$platform." >&2; exit 1; }; \
		sbom_outputs+=("$$sbom_tmp"); \
		sbom_destinations+=("$$platform_sbom"); \
	done; \
	for ((i = 0; i < $${#sbom_outputs[@]}; i++)); do \
		mv "$${sbom_outputs[i]}" "$${sbom_destinations[i]}"; \
	done; \
	rm "$$manifest_file"; \
	rmdir "$$sbom_tmp_dir"; \
	trap - EXIT

mokka-control-plane-image-attest: ## Attest each Mokka control-plane child manifest with its platform SPDX JSON SBOM
	@set -eu; \
	image="$${MOKKA_CONTROL_PLANE_IMAGE:-}"; \
	platforms="$${MOKKA_CONTROL_PLANE_PLATFORMS:-}"; \
	digest_file="$${MOKKA_CONTROL_PLANE_DIGEST_FILE:-}"; \
	sbom_file="$${MOKKA_CONTROL_PLANE_SBOM_FILE:-}"; \
	docker_cmd="$${MOKKA_CONTROL_PLANE_DOCKER:-}"; \
	cosign_cmd="$${MOKKA_CONTROL_PLANE_COSIGN:-}"; \
	if [[ -z "$$image" || -z "$$platforms" || -z "$$digest_file" || -z "$$sbom_file" || -z "$$docker_cmd" || -z "$$cosign_cmd" ]]; then \
		echo "ERROR: MOKKA_CONTROL_PLANE_IMAGE, MOKKA_CONTROL_PLANE_PLATFORMS, MOKKA_CONTROL_PLANE_DIGEST_FILE, MOKKA_CONTROL_PLANE_SBOM_FILE, MOKKA_CONTROL_PLANE_DOCKER, and MOKKA_CONTROL_PLANE_COSIGN are required." >&2; \
		exit 2; \
	fi; \
	image_name="$${image##*/}"; \
	if [[ "$$image" == *"@"* || "$$image_name" == *":"* || "$$image" =~ [[:space:]] ]]; then \
		echo "ERROR: MOKKA_CONTROL_PLANE_IMAGE must be an untagged repository without whitespace: $$image" >&2; \
		exit 2; \
	fi; \
	command -v "$$docker_cmd" >/dev/null 2>&1 || { echo "ERROR: required buildx frontend not found: $$docker_cmd" >&2; exit 2; }; \
	command -v "$$cosign_cmd" >/dev/null 2>&1 || { echo "ERROR: required signing tool not found: $$cosign_cmd" >&2; exit 2; }; \
	[[ -f "$$digest_file" ]] || { echo "ERROR: digest file not found: $$digest_file" >&2; exit 2; }; \
	digest="$$(cat "$$digest_file")"; \
	digest_raw="$$(cat "$$digest_file"; printf x)"; \
	if [[ ! "$$digest" =~ ^sha256:[0-9a-f]{64}$$ ]] || { [[ "$$digest_raw" != "$${digest}x" ]] && [[ "$$digest_raw" != "$$digest"$$'\n'x ]]; }; then \
		echo "ERROR: $$digest_file must contain exactly one immutable sha256 digest." >&2; \
		exit 2; \
	fi; \
	manifest_file="$$(mktemp)"; \
	trap 'rm -f -- "$$manifest_file"' EXIT; \
	"$$docker_cmd" buildx imagetools inspect "$$image@$$digest" --format '{{range .Manifest.Manifests}}{{printf "%s/%s" .Platform.OS .Platform.Architecture}}{{with .Platform.Variant}}{{printf "/%s" .}}{{end}}{{printf " %s\n" .Digest}}{{end}}' > "$$manifest_file"; \
	IFS=',' read -r -a configured_platforms <<< "$$platforms"; \
	child_digests=(); \
	sbom_predicates=(); \
	for platform in "$${configured_platforms[@]}"; do \
		child_digest="$$(awk -v platform="$$platform" '$$1 == platform || index($$1, platform "/") == 1 { print $$2 }' "$$manifest_file")"; \
		child_digest_raw="$$(awk -v platform="$$platform" '$$1 == platform || index($$1, platform "/") == 1 { print $$2 }' "$$manifest_file"; printf x)"; \
		if [[ ! "$$child_digest" =~ ^sha256:[0-9a-f]{64}$$ ]] || [[ "$$child_digest_raw" != "$$child_digest"$$'\n'x ]]; then \
			echo "ERROR: expected exactly one child manifest digest for $$platform in $$image@$$digest." >&2; \
			exit 1; \
		fi; \
		platform_key="$${platform//\//-}"; \
		platform_sbom="$$sbom_file.$$platform_key"; \
		[[ -s "$$platform_sbom" ]] || { echo "ERROR: SPDX JSON SBOM not found or empty for $$platform: $$platform_sbom" >&2; exit 2; }; \
		child_digests+=("$$child_digest"); \
		sbom_predicates+=("$$platform_sbom"); \
	done; \
	for ((i = 0; i < $${#child_digests[@]}; i++)); do \
		"$$cosign_cmd" attest --yes --predicate "$${sbom_predicates[i]}" --type spdxjson "$$image@$${child_digests[i]}"; \
	done; \
	rm "$$manifest_file"; \
	trap - EXIT


# GO_TEST_FLAGS adds `go test` flags to `test` and `test-privileged`, and
# GO_TEST_PACKAGES narrows `test` to some packages. The flake-hunt workflow sets
# them (-count, -json, -run, one shard's packages); unset, both targets run as
# they always have.
GO_TEST_FLAGS ?=
GO_TEST_PACKAGES ?= ./...
PRIVILEGED_TEST_PACKAGES ?= ./internal/fsutil/... ./internal/agent/gpudriver/... ./internal/agent/imex/... ./internal/agent/netdev/... ./internal/procfshook/... ./internal/agent/sysoverlay/... ./internal/rdmadev/... ./internal/ib/sysfs/...

.PHONY: test
test: ## Run unit tests with race detection and coverage
	@$(GO_CMD) test -v -race -coverprofile=coverage.out -covermode=atomic $(GO_TEST_FLAGS) $(GO_TEST_PACKAGES)

# The flake-hunt workflow's summary: FLAKE_HUNT_RESULTS holds one directory per
# runner, each with results.json and exit-code. Fails when any test failed.
.PHONY: flake-report
flake-report: ## Summarize flake-hunt results in FLAKE_HUNT_RESULTS as a Markdown table of failed tests
	@$(GO_CMD) run ./hack/tools/flake-report $(FLAKE_HUNT_RESULTS)/*/

.PHONY: print-privileged-test-packages
print-privileged-test-packages:
	@echo $(PRIVILEGED_TEST_PACKAGES)

.PHONY: license-fmt
license-fmt: addlicense ## Add Apache-2.0 headers to tracked source files missing them.
	@$(LICENSE_FILES) | xargs -r $(ADDLICENSE) -c "NVIDIA CORPORATION" -l apache -y 2026

.PHONY: license-header-check
license-header-check: addlicense ## Verify tracked source files contain license headers.
	@$(LICENSE_FILES) | xargs -r $(ADDLICENSE) -check -c "NVIDIA CORPORATION" -l apache

# internal/fsutil and internal/agent/gpudriver skip their bind-mount, mknod
# and Stage tests outside root on Linux (skipUnlessRootLinux) — the `test`
# target above always runs as the invoking user, so those never execute
# there. GOPROXY=off and the GOMODCACHE mount are what let this run offline:
# `test` already downloaded and verified everything this needs on the same
# runner, in the same job, moments earlier. The mount has to be writable —
# Go's module cache takes a lock file even to read from it — which is fine
# on a CI runner thrown away at the end of the job, less so reused locally.
.PHONY: test-privileged
test-privileged: ## Run internal/fsutil, internal/agent/gpudriver, internal/agent/imex, internal/agent/netdev, internal/procfshook, internal/agent/sysoverlay, internal/rdmadev and internal/ib/sysfs as root in a privileged container, for the tests `test` always skips
	@docker run --rm --privileged \
		-e GOPROXY=off \
		-v "$(CURDIR)":/src -w /src \
		-v "$(shell $(GO_CMD) env GOMODCACHE)":/go/pkg/mod \
		golang:$(shell ./hack/golang-version.sh) \
		go test -v $(GO_TEST_FLAGS) $(PRIVILEGED_TEST_PACKAGES)

HELM_CHART_DIR      := deployments/nvml-mock/helm/nvml-mock
CRDS_HELM_CHART_DIR := deployments/mokka-crds/helm/mokka-crds
HELM_DOCS_VERSION   ?= v1.14.2
CRD_REF_DOCS_VERSION ?= v0.3.0

.PHONY: helm-docs
helm-docs: ## Generate the published nvml-mock Helm values reference
	$(GO_CMD) run github.com/norwoodj/helm-docs/cmd/helm-docs@$(HELM_DOCS_VERSION) \
		-c $(HELM_CHART_DIR) \
		-g $(HELM_CHART_DIR) \
		-o ../../../../docs/helm-chart-values.md \
		--skip-version-footer

.PHONY: crd-docs
crd-docs: ## Generate the Control Plane API reference documentation
	@echo "Generating the Control Plane API reference into $(CRD_DOCS_OUT).."
	@$(GO_CMD) run github.com/elastic/crd-ref-docs@$(CRD_REF_DOCS_VERSION) \
		--config hack/crd-ref-docs-config.yaml \
		--source-path api/v1alpha1 \
		--output-path docs \
		--renderer markdown \
		--output-mode single \
		--max-depth 20
	@awk 'BEGIN { print "<!--"; print "SPDX-License-Identifier: Apache-2.0"; print "SPDX-FileCopyrightText: Copyright 2026 NVIDIA CORPORATION"; print "-->"; print "" } { print }' docs/out.md > $(CRD_DOCS_OUT).tmp
	@perl -0pi -e 's/\n+\z/\n/' $(CRD_DOCS_OUT).tmp
	@mv $(CRD_DOCS_OUT).tmp $(CRD_DOCS_OUT)
	@unlink docs/out.md

# Drives the built libnvidia-ml.so through go-nvml over the real C ABI.
# Docker-based, hence separate from the `go test` run.
.PHONY: test-mocknvml-bridge
test-mocknvml-bridge:
	$(MAKE) -C tests/mocknvml test

.PHONY: mockfs-shim
mockfs-shim: ## Build the mockfs LD_PRELOAD shim (libmockfs.so)
	@$(MAKE) -C shims/libmockfs

.PHONY: test-mockfs
test-mockfs: mockfs-shim ## Run mockfs integration tests
	@$(GO_CMD) test -tags integration -v ./shims/libmockfs/...

.PHONY: test-nvidia-imex-shim
test-nvidia-imex-shim: build ## Run nvidia-imex-shim integration tests
	@$(GO_CMD) test -v ./shims/nvidia-imex-shim/...

.PHONY: test-imex-archives
test-imex-archives: ## Download the IMEX archives pinned in imex.lock.json and verify each stages
	@MOKKA_IMEX_DOWNLOAD_TEST=1 $(GO_CMD) test -run '^TestPinnedOfficialArchives$$' -v ./internal/agent/imex

# The IMEX binaries image carries the archive pinned in imex.lock.json, for the
# chart's imex.binaries.image. Mokka does not publish it: load it into the
# cluster (`kind load docker-image`) or push it to a private registry.
# IMEX_ARCHIVE_DIR keeps the downloaded archives (empty: the user cache
# directory); once it holds a verified copy, the build needs no network.
IMEX_ARCHIVE_DIR ?=
IMEX_BINARIES_ARCH ?= $(shell $(GO_CMD) env GOARCH)
IMEX_VERSION = $(shell sed -n 's/^ *"version": *"\([^"]*\)".*/\1/p' internal/agent/imex/imex.lock.json)
IMEX_BINARIES_IMAGE ?= mokka-imex:$(IMEX_VERSION)
# Prints the image build context it lays out.
IMEX_ARCHIVES = $(GO_CMD) run ./hack/tools/imex-archives -dir '$(IMEX_ARCHIVE_DIR)' -arch '$(IMEX_BINARIES_ARCH)'

.PHONY: imex-archive
imex-archive: ## Download and verify the pinned IMEX archive into IMEX_ARCHIVE_DIR, without building the image
	@$(IMEX_ARCHIVES)

.PHONY: imex-binaries-image
imex-binaries-image: ## Build the IMEX binaries image for imex.binaries.image from the pinned NVIDIA archive (not published)
	@context="$$($(IMEX_ARCHIVES))" && \
	docker buildx build --load --platform 'linux/$(IMEX_BINARIES_ARCH)' --build-arg IMEX_VERSION='$(IMEX_VERSION)' \
		-f deployments/imex-binaries/Dockerfile -t '$(IMEX_BINARIES_IMAGE)' "$$context"

.PHONY: verify-greptile
verify-greptile: ## Validate the .greptile review configuration
	@bash hack/verify-greptile-config.sh

.PHONY: verify-security-insights
verify-security-insights: ## Validate .github/security-insights.yml against the pinned OpenSSF Security Insights schema
	@./hack/verify-security-insights.sh

.PHONY: actionlint
actionlint: ## Validate GitHub Actions workflows
	@./hack/actionlint.sh

.PHONY: addlicense
addlicense: $(ADDLICENSE) ## Download addlicense locally if necessary.

$(ADDLICENSE):
	@mkdir -p "$(BIN_DIR)"
	@GOBIN="$(abspath $(BIN_DIR))" $(RETRY_GO_FETCH) $(GO_CMD) install github.com/google/addlicense@$(ADDLICENSE_VERSION)

REPOSITORY_AUTOMATION_DIR := .github/actions/repo-automation

.PHONY: repository-automation-ci
repository-automation-ci: ## Validate and package the repository automation action
	cd $(REPOSITORY_AUTOMATION_DIR) && npm ci
	cd $(REPOSITORY_AUTOMATION_DIR) && npm test
	cd $(REPOSITORY_AUTOMATION_DIR) && npm run lint
	cd $(REPOSITORY_AUTOMATION_DIR) && npm audit --audit-level=high
	node --test '.github/scripts/issue-commands/*.test.js'
	node --test '.github/scripts/retire-merge-policy/*.test.js'
	make actionlint
	cd $(REPOSITORY_AUTOMATION_DIR) && npm run package
	cd $(REPOSITORY_AUTOMATION_DIR) && git diff --exit-code -- dist

.PHONY: helm-tests
helm-tests: ## Run the nvml-mock chart unit test suite
	helm unittest $(HELM_CHART_DIR)

# ---------------------------------------------------------------------------
# Changelog (changie)
# Entries are recorded as fragments under .changes/unreleased/ instead of edits
# to CHANGELOG.md, so concurrent PRs never conflict. A maintainer
# folds the pending fragments into CHANGELOG.md when cutting a release.
# ---------------------------------------------------------------------------
CHANGIE_VERSION ?= v1.26.0
CHANGIE := $(BIN_DIR)/changie

.PHONY: changie
changie: $(CHANGIE) ## Install changie into tmp/bin if missing
$(CHANGIE):
	@mkdir -p $(BIN_DIR)
	@echo "🚚 Downloading changie $(CHANGIE_VERSION).."
	@GOBIN=$(BIN_DIR) $(RETRY_GO_FETCH) $(GO_CMD) install github.com/miniscruff/changie@$(CHANGIE_VERSION)

# `changie new --interactive=false` demands a value for every declared custom
# key, including optional ones, so the scriptable path writes the fragment
# directly — same layout and file name format as changie's own output.
# KIND / BODY / ISSUE are read from the environment rather than interpolated:
# make exports command-line variables, and entry bodies are full of backticks
# and quotes that would otherwise be re-parsed by the shell.
# File names have one-second resolution, so the name is claimed with noclobber
# (an exclusive create) and a taken second waits for the next one; two calls
# within the same second would otherwise leave a single fragment.
.PHONY: changelog
changelog: changie ## Add a changelog fragment: make changelog KIND=Fixed BODY="..." [ISSUE=636]
	@if [ -n "$$KIND" ] && [ -n "$$BODY" ]; then \
		grep -q "^  - label: $$KIND\$$" .changie.yaml || { echo "unknown KIND '$$KIND' — pick one of: $$(awk '/^  - label: /{print $$NF}' .changie.yaml | paste -sd'|' -)"; exit 1; }; \
		n=0; until out=".changes/unreleased/$$KIND-$$(date '+%Y%m%d-%H%M%S').yaml"; (set -C; : > "$$out") 2>/dev/null; do \
			n=$$((n + 1)); [ $$n -lt 5 ] || { echo "cannot create a fragment under .changes/unreleased/"; exit 1; }; sleep 1; \
		done; \
		{ \
			printf 'kind: %s\nbody: |-\n' "$$KIND"; \
			printf '%s\n' "$$BODY" | sed 's/^/  /'; \
			printf 'time: %s\n' "$$(date -u '+%Y-%m-%dT%H:%M:%SZ')"; \
			test -z "$$ISSUE" || printf 'custom:\n  Issue: "%s"\n' "$$ISSUE"; \
		} > "$$out"; \
		echo "Created $$out"; \
	elif [ -n "$$KIND" ] || [ -n "$$BODY" ]; then \
		echo "Both KIND and BODY must be set for non-interactive mode"; exit 1; \
	else \
		$(CHANGIE) new; \
	fi

# RELEASE_VERSION rather than VERSION: the latter is the image tag version and
# already carries a default, which would silently fold a release as 0.0.1.
.PHONY: changelog-preview
changelog-preview: changie ## Preview the next release section without writing: make changelog-preview RELEASE_VERSION=0.5.0
	@test -n "$(RELEASE_VERSION)" || { echo "RELEASE_VERSION is required, e.g. make changelog-preview RELEASE_VERSION=0.5.0"; exit 1; }
	@CHANGIE=$(CHANGIE) bash hack/changelog-fold.sh --dry-run $(RELEASE_VERSION)

.PHONY: changelog-release
changelog-release: changie ## Maintainers: fold unreleased fragments into CHANGELOG.md as RELEASE_VERSION
	@test -n "$(RELEASE_VERSION)" || { echo "RELEASE_VERSION is required, e.g. make changelog-release RELEASE_VERSION=0.5.0"; exit 1; }
	@CHANGIE=$(CHANGIE) bash hack/changelog-fold.sh $(RELEASE_VERSION)

.PHONY: verify-release
verify-release: ## Maintainers: verify a published release's runs, images, charts and signatures: make verify-release RELEASE_VERSION=0.5.0
	@test -n "$(RELEASE_VERSION)" || { echo "RELEASE_VERSION is required, e.g. make verify-release RELEASE_VERSION=0.5.0"; exit 1; }
	@bash hack/verify-release.sh $(RELEASE_VERSION)

.PHONY: helm-crds-tests
helm-crds-tests: ## Lint + template-render the mokka-crds chart
	helm lint $(CRDS_HELM_CHART_DIR)
	helm template mokka-crds $(CRDS_HELM_CHART_DIR) > /dev/null

# The oldest Kubernetes that the chart's kubeVersion allows is also the strictest
# with the CRDs: it refuses CEL rules that it estimates to cost too much, and its
# estimates are higher than those of later versions.
CRDS_KIND_NODE_IMAGE   ?= kindest/node:v1.28.0@sha256:b7a4cad12c197af3ba43202d3efe03246b3f0793f162afb40a33c923952d5b31
CRDS_KIND_CLUSTER_NAME := mokka-crds-install-test

.PHONY: helm-crds-install-test
helm-crds-install-test: ## Install the mokka-crds chart on the oldest supported Kubernetes, in a throwaway kind cluster
	@mkdir -p tmp
	@export KUBECONFIG=$(CURDIR)/tmp/$(CRDS_KIND_CLUSTER_NAME).kubeconfig; \
	trap 'kind delete cluster --name $(CRDS_KIND_CLUSTER_NAME)' EXIT; \
	kind create cluster --name $(CRDS_KIND_CLUSTER_NAME) --image $(CRDS_KIND_NODE_IMAGE) && \
	helm install mokka-crds $(CRDS_HELM_CHART_DIR) --wait

# Unit tests for the e2e harness itself (framework/*). They are behind the `e2e`
# build tag, so the untagged CI unit-test run skips them, and `make e2e` targets
# only the Ginkgo suite package ./tests/e2e/go -- neither reaches these. They
# need no cluster and no kubectl: the one that shells out substitutes a stub on
# PATH.
.PHONY: test-e2e-framework
test-e2e-framework:
	$(GO_CMD) test -tags e2e -race ./tests/e2e/go/framework/...

KIND_NODE_IMAGE   ?= kindest/node:v1.35.0@sha256:452d707d4862f52530247495d180205e029056831160e22870e37e3f6c1ac31f
# Cluster profile (select via PROFILE=<name>):
#   - PROFILE=default (default)  local/kind/default.kind.yaml        (1 CP + 2 workers labelled a100 / t4)
#   - PROFILE=compute-domain     local/kind/compute-domain.kind.yaml (1 CP + 4 workers in two cliques of two)
# Consumer selection (--gpu-operator / --dra / --fgo / --multi-gpu-profile)
# happens in the Tiltfile — the default cluster shape supports every consumer
# scenario without a rebuild.
# compute-domain also changes the cluster name because topology.yaml
# hardcodes worker names as <cluster-name>-worker[N] — see
# local/compute-domain/topology.yaml and local/kind/compute-domain.kind.yaml.
# Note: distinct from Tilt's --gpu-profile (a100|gb200|...) — this PROFILE
# picks the Kind cluster topology; --gpu-profile picks the simulated GPU.
PROFILE ?= default
_VALID_PROFILES := default compute-domain
ifeq ($(filter $(PROFILE),$(_VALID_PROFILES)),)
$(error PROFILE=$(PROFILE) is not valid. Choose one of: $(_VALID_PROFILES))
endif
KIND_CLUSTER_NAME   ?= $(if $(filter compute-domain,$(PROFILE)),mokka-compute-domain,mokka)
KIND_CLUSTER_CONFIG ?= local/kind/$(PROFILE).kind.yaml

.PHONY: image-load cluster-create cluster-delete
cluster-create:
	@kind create cluster --name $(KIND_CLUSTER_NAME) --image $(KIND_NODE_IMAGE) --config $(KIND_CLUSTER_CONFIG)

cluster-delete:
	@kind delete cluster --name $(KIND_CLUSTER_NAME)

# Stage a pre-built image into the local docker daemon from a tarball:
#
#   make image-load TARBALL=/tmp/nvml-mock.tar IMAGE=nvml-mock:e2e
#
# CI hands each e2e leg its images this way (run-scoped workflow artifacts
# instead of a registry), and this target is how a leg loads one.
# Asserting IMAGE matters because these refs carry no registry host: a mismatch
# between what the producer tagged and what the consumer expects would otherwise
# stay invisible until kubelet fell through to Docker Hub and the pod failed to
# start, far from the cause. TARBALL is deleted on success — it is dead weight
# once the image is in the daemon, and creating a Kind cluster and loading
# images into its nodes right afterwards needs the disk.
image-load:
	@if [ -z "$(TARBALL)" ] || [ -z "$(IMAGE)" ]; then \
		echo "ERROR: usage: make image-load TARBALL=<path/to/image.tar> IMAGE=<repo:tag>"; \
		exit 1; \
	fi
	@docker load -i "$(TARBALL)"
	@docker image inspect "$(IMAGE)" >/dev/null 2>&1 || { \
		echo "ERROR: $(TARBALL) did not yield $(IMAGE)"; \
		exit 1; \
	}
	@rm -f "$(TARBALL)"
	@echo "Loaded $(IMAGE) from $(TARBALL)"

# ---------------------------------------------------------------------------
# Go end-to-end suite (tests/e2e) — the Go port of the shell demos under docs/guides/.
# One entrypoint for local + CI. Tilt owns the cluster and the image. The suite
# attaches to them and asserts. Only the scenarios that need a different shape
# reshape the mock, and they use `helm upgrade --install`. A SINGLE shared
# multi-node cluster is created once and every selected profile runs against it
# (profile switch = `helm upgrade`, not a cluster rebuild). Defaults to gb200;
# scope with E2E_PROFILES / E2E_GINKGO_FLAGS. Examples:
#   make e2e                       # gb200
#   make e2e E2E_PROFILES=a100     # fast inner loop, single profile
#   make e2e E2E_GINKGO_FLAGS='--label-filter="(nvidia-smi || nvlink) && !dra && !gpu-operator && !multi-node && !nri && !nfd && !network-operator && !gpu-nic && !numa && !mig && !dra-compute-domain && !vgpu && !cc && !kwok && !topograph"'
#   make e2e-dra                   # DRA scenario
#   make e2e-compute-domain        # ComputeDomains through the DRA driver (two-rack cluster)
#   make e2e-gpu-operator          # GPU Operator scenario
#   make e2e-multi-node            # heterogeneous A100/T4 multi-node scenario
#   make e2e-nri                   # NRI injection scenario
#   make e2e-nfd                   # NFD label-provenance scenario
#   make e2e-network-operator      # Network Operator's NFD labels NIC nodes; the operator places its SR-IOV device plugin on them only (gb300 or vrnvl72)
#   make e2e-gpu-nic               # one DRA claim takes a GPU and a NIC on its NUMA node through dranet (gb300 or vrnvl72)
#   make e2e-mig                   # MIG scenario, device plugin in migStrategy=single
#   make e2e-vgpu                  # vGPU host and guest scenario
#   make e2e-cc                    # Confidential Computing scenario (h100)
#   make e2e-rdma-topo             # rdma_topo lists the GB300 NIC-GPU pairs (gb300)
#   make e2e-rdma-topo E2E_PROFILES=vrnvl72  # ... or the vrnvl72 NUMA groups
#   make e2e-topograph             # the pinned Topograph release maps GB300 NICs to GPUs
# E2E_GINKGO_FLAGS replaces the default filter. Shared check labels span
# scenarios; keep the exclusions above for a standalone subset.
# CI builds the image once per run. Every leg loads it into Kind and sets
# E2E_IMAGE to that ref. The reshaping scenarios set the DaemonSet to this ref.
#
# NOTE: this targets ./tests/e2e/go (the Ginkgo suite package) only, NOT
# ./tests/e2e/go/... — the subpackages (profile, ibutil) hold plain `go test`
# unit tests (e.g. the profile drift-guard oracle, which always checks ALL
# profiles regardless of E2E_PROFILES). Those run in the normal unit-test/CI
# path; keeping them out of `make e2e` means the output reflects only the
# E2E_PROFILES-scoped cluster suite.
# ---------------------------------------------------------------------------
GINKGO ?= $(GO_CMD) run github.com/onsi/ginkgo/v2/ginkgo
E2E_TIMEOUT ?= 90m
E2E_DEFAULT_LABEL_FILTER ?= !dra && !gpu-operator && !multi-node && !nri && !nfd && !network-operator && !gpu-nic && !numa && !mig && !dra-compute-domain && !vgpu && !cc && !kwok && !topograph
E2E_GINKGO_FLAGS ?= --label-filter='$(E2E_DEFAULT_LABEL_FILTER)'

.PHONY: e2e e2e-dra e2e-compute-domain e2e-gpu-operator e2e-multi-node e2e-nri e2e-nfd e2e-network-operator e2e-gpu-nic e2e-numa e2e-mig e2e-vgpu e2e-cc e2e-rdma-topo e2e-topograph

# `set -o pipefail` is inline on purpose; do not drop it as redundant with
# .SHELLFLAGS. GNU Make ignores .SHELLFLAGS before 3.82 and macOS ships 3.81,
# so on a developer machine this recipe otherwise returns tee's status and a
# failed suite exits 0 — see issue #560 and tests/makefile/makefile_test.go.
e2e: ## Run the Ginkgo e2e suite against E2E_CLUSTER_NAME/E2E_KUBE_CONTEXT (default mokka/kind-mokka); scope with E2E_PROFILES / E2E_GINKGO_FLAGS
	set -o pipefail; $(GINKGO) --tags=e2e -v --timeout=$(E2E_TIMEOUT) --fail-on-empty $(E2E_GINKGO_FLAGS) ./tests/e2e/go | tee e2e.log

.PHONY: e2e-kwok-setup e2e-kwok
KWOK_E2E_CLUSTER ?= mokka-kwok-e2e
KWOK_E2E_IMAGE ?=
e2e-kwok-setup: ## Install KWOK and both Mokka services into the KWOK e2e kind cluster
	tilt ci --context "kind-$(KWOK_E2E_CLUSTER)" -- --kwok $(if $(KWOK_E2E_IMAGE),--nvmlmock-image="$(KWOK_E2E_IMAGE)")

e2e-kwok: ## Check KWOK rack binding and node daemon placement
	E2E_CLUSTER_NAME="$(KWOK_E2E_CLUSTER)" E2E_KUBE_CONTEXT="kind-$(KWOK_E2E_CLUSTER)" $(MAKE) e2e E2E_GINKGO_FLAGS='--label-filter=kwok'

e2e-dra: ## e2e — DRA scenario
	$(MAKE) e2e E2E_GINKGO_FLAGS='--label-filter=dra'

# Needs the two-rack cluster, tests/e2e/kind-compute-domain-racks.yaml, with
# `tilt ci -- --compute-domain --dra`. Set E2E_IMEX_BINARIES_IMAGE to keep the
# node agent from downloading IMEX.
e2e-compute-domain: ## e2e — ComputeDomains through the unmodified DRA driver
	$(MAKE) e2e E2E_GINKGO_FLAGS='--label-filter=dra-compute-domain'

e2e-gpu-operator: ## e2e — GPU Operator scenario
	$(MAKE) e2e E2E_GINKGO_FLAGS='--label-filter=gpu-operator'

e2e-multi-node: ## e2e — heterogeneous a100/t4 cluster
	$(MAKE) e2e E2E_PROFILES=a100,t4 E2E_GINKGO_FLAGS='--label-filter=multi-node'

e2e-nri: ## e2e — NRI injection scenario
	$(MAKE) e2e E2E_GINKGO_FLAGS='--label-filter=nri'

# E2E_PROFILES is pinned rather than inherited from DefaultProfiles. The nfd
# spec hardcodes a100 (scenario_nfd_test.go), because the PCI vendor label is
# vendor-only and byte-identical across profiles. Without this the harness
# inherits gb200 and announces a profile the run never instantiates — a green
# log then reads exactly like one that did exercise gb200.
e2e-nfd: ## e2e — NFD label-provenance scenario (pinned to a100)
	$(MAKE) e2e E2E_PROFILES=a100 E2E_GINKGO_FLAGS='--label-filter=nfd'

# Set E2E_PROFILES to the profile the cluster runs: gb300 (the default) or
# vrnvl72, the profiles whose NIC functions the scenario pins. It needs two
# workers: it keeps the profile on one and gives the other an a100 release
# without NICs.
e2e-network-operator: ## e2e — the Network Operator labels NIC nodes from the merged /sys and places its SR-IOV device plugin there only (E2E_PROFILES, default gb300)
	$(MAKE) e2e E2E_PROFILES=$(or $(E2E_PROFILES),gb300) E2E_GINKGO_FLAGS='--label-filter=network-operator'

# Needs the GPU DRA driver (`tilt ci -- --dra`); the scenario installs dranet
# itself. Set E2E_PROFILES to the profile the cluster runs: gb300 (the
# default) or vrnvl72. It runs the profile's NICs on InfiniBand and on
# Ethernet in turn, and skips a leg the profile's NICs can't run.
e2e-gpu-nic: ## e2e — one DRA claim takes a GPU and a NIC on the GPU's NUMA node through dranet (E2E_PROFILES, default gb300)
	$(MAKE) e2e E2E_PROFILES=$(or $(E2E_PROFILES),gb300) E2E_GINKGO_FLAGS='--label-filter=gpu-nic'

# NUMA uses one explicit two-zone fixture; CPU counts come from the worker.
e2e-numa: ## e2e — real NFD publishes NUMA resources and tracks allocation
	$(MAKE) e2e E2E_PROFILES=a100 E2E_GINKGO_FLAGS='--label-filter=numa'

# E2E_PROFILES is the caller's, as for the sibling scenario targets. Pinning it
# here would be a command-line assignment to the sub-make, which outranks the
# environment: every CI matrix leg would run the pinned set rather than its own
# profile. Pick profiles that declare a partitioning — the scenario skips the
# boards that cannot partition, and the chart refuses a capable board with no
# layout from either the profile or gpu.mig.gpuInstances.
e2e-mig: ## e2e — MIG scenario with the device plugin in migStrategy=single
	$(MAKE) e2e E2E_GINKGO_FLAGS='--label-filter=mig'

e2e-vgpu: ## e2e — vGPU host and guest scenario
	$(MAKE) e2e E2E_GINKGO_FLAGS='--label-filter=vgpu'

e2e-cc: ## e2e — Confidential Computing scenario (pins h100)
	$(MAKE) e2e E2E_PROFILES=h100 E2E_GINKGO_FLAGS='--label-filter=cc'

# rdma_topo also runs in the gb300 and vrnvl72 legs of `make e2e`; this runs it
# alone. Set E2E_PROFILES to the profile the cluster runs, gb300 (the default)
# or vrnvl72: each profile's spec skips on the other.
e2e-rdma-topo: ## e2e — rdma_topo on the rendered PCI tree: GB300 NIC-GPU pairs or vrnvl72 NUMA groups (E2E_PROFILES, default gb300)
	$(MAKE) e2e E2E_PROFILES=$(or $(E2E_PROFILES),gb300) E2E_GINKGO_FLAGS='--label-filter=rdma-topo'
# The Topograph e2e installs the Topograph release pinned in
# tests/e2e/topograph.lock.json. Needs nvml-mock on gb300 with
# tests/e2e/ci/nvml-mock-topograph.values.yaml.
e2e-topograph: ## e2e — the pinned Topograph release maps each GB300 Ethernet NIC to its GPU and switch
	$(MAKE) e2e E2E_PROFILES=gb300 E2E_GINKGO_FLAGS='--label-filter=topograph'

##@ Documentation

# The docs site is MkDocs Material. CI calls these same targets so a failure
# reproduces locally with one command.
MKDOCS ?= mkdocs

# uv manages the toolchain, installed from the pinned requirements-docs.txt.
# It goes into a project-local virtualenv rather than the system interpreter:
# `uv pip install` refuses a non-virtual environment outright, and --system
# resolves whichever interpreter uv happens to find first (an Xcode python3.9
# on macOS) or trips Debian's externally-managed marker on the CI runner.
# Naming the venv sidesteps both.
UV                  ?= uv
DOCS_VENV           ?= $(CURDIR)/.venv-docs
DOCS_PYTHON_VERSION ?= 3.12

# Put the venv ahead of PATH for the build targets instead of asking anyone to
# activate it. The entry is inert when the venv is absent, so `make docs` still
# works for someone who has mkdocs on PATH by other means.
DOCS_PATH := PATH="$(DOCS_VENV)/bin:$$PATH"

.PHONY: docs-deps docs-build docs-serve docs-test docs-check-exclusion docs managed-eks-terraform-check

# Missing uv is a hard failure, not a pip fallback. A fallback would let CI and
# a developer resolve different interpreters while both report success, which is
# the divergence the pinned manifest exists to prevent.
# --clear because `uv venv` refuses to write over an existing environment, so
# without it this target succeeds once and then fails on every re-run, which
# is also how it would behave for anyone who already had a .venv-docs.
docs-deps: ## Install the pinned MkDocs toolchain into .venv-docs using uv
	@command -v $(UV) >/dev/null 2>&1 || { \
		echo "ERROR: uv not found on PATH. The docs toolchain is managed with uv."; \
		echo "  Install it with:  brew install uv"; \
		echo "               or:  curl -LsSf https://astral.sh/uv/install.sh | sh"; \
		echo "  Docs: https://docs.astral.sh/uv/getting-started/installation/"; \
		exit 1; \
	}
	$(UV) venv --clear --python $(DOCS_PYTHON_VERSION) $(DOCS_VENV)
	$(UV) pip install --python $(DOCS_VENV) -r requirements-docs.txt
	@echo "MkDocs installed into $(DOCS_VENV); make docs picks it up with no activation."

docs-test: ## Test virtual MEP publishing without network or a cluster
	$(DOCS_PATH) python hack/test_mkdocs_meps.py

docs-build: ## Build the documentation site (strict: broken links fail)
	$(DOCS_PATH) $(MKDOCS) build --strict

docs-serve: ## Serve the documentation site locally on :8000
	$(DOCS_PATH) $(MKDOCS) serve

# docs/plans/ and docs/superpowers/ are gitignored scratch directories, so they
# are absent in CI and grepping the built site for them would pass no matter
# what. Plant a file and prove exclude_docs drops it, so this fails if that
# config is removed.
docs-check-exclusion: ## Verify gitignored internal plans cannot reach the site
	@set -eu; \
	export PATH="$(DOCS_VENV)/bin:$$PATH"; \
	mkdir -p "$(CURDIR)/tmp"; \
	canary=$$(mktemp -d "$(CURDIR)/tmp/docs-canary.XXXXXX"); \
	trap 'rm -rf -- "$$canary"' EXIT; \
	cp -R docs "$$canary/docs"; \
	mkdir -p "$$canary/docs/plans" "$$canary/docs/superpowers"; \
	printf '# Internal\n\nPAGES_EXCLUSION_CANARY\n' > "$$canary/docs/plans/_canary.md"; \
	cp "$$canary/docs/plans/_canary.md" "$$canary/docs/superpowers/_canary.md"; \
	printf 'INHERIT: %s/mkdocs.yml\ndocs_dir: %s/docs\nsite_dir: %s/site\nhooks: [%s/hack/mkdocs_meps.py]\nwatch: [%s/enhancements/meps]\n' "$(CURDIR)" "$$canary" "$$canary" "$(CURDIR)" "$(CURDIR)" > "$$canary/mkdocs.yml"; \
	$(MKDOCS) build --strict --config-file "$$canary/mkdocs.yml" >/dev/null; \
	if grep -rq 'PAGES_EXCLUSION_CANARY' "$$canary/site"/; then \
		echo "ERROR: docs/plans/ leaked into the site; check exclude_docs in mkdocs.yml"; \
		exit 1; \
	fi; \
	echo "exclude_docs verified: internal plans are not published"

docs: docs-test docs-check-exclusion docs-build ## Verify exclusion then build the site

MANAGED_EKS_TERRAFORM_DIR := docs/guides/install/aws/eks/terraform
TERRAFORM                 ?= terraform

managed-eks-terraform-check: ## Format and validate the managed EKS Terraform without AWS credentials
	$(TERRAFORM) -chdir=$(MANAGED_EKS_TERRAFORM_DIR) fmt -check -recursive
	TF_IN_AUTOMATION=1 $(TERRAFORM) -chdir=$(MANAGED_EKS_TERRAFORM_DIR) init \
		-backend=false -input=false -lockfile=readonly
	TF_IN_AUTOMATION=1 $(TERRAFORM) -chdir=$(MANAGED_EKS_TERRAFORM_DIR) validate
