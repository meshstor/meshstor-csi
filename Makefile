# Copyright 2025, 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

# Image URL to use all building/pushing image targets. Development builds have
# an image repository of their own; a release overrides IMG with
# ghcr.io/meshstor/meshstor-csi, which the chart pulls as
# repo.meshstor.io/meshstor/meshstor-csi.
IMG ?= ghcr.io/meshstor/meshstor-csi-edge:edge
IMG_TEST ?= ghcr.io/meshstor/meshstor-test:edge

# Version metadata injected into internal/csidriver/csi_version.go at build
# time. Override any of these by exporting them before invoking make (e.g. a
# release pipeline can pin DRIVER_VERSION=v0.4.0).
GIT_COMMIT     ?= $(shell git rev-parse HEAD 2>/dev/null)
DRIVER_VERSION ?= $(shell git describe --tags --dirty 2>/dev/null || ( \
    branch=$$(git rev-parse --abbrev-ref HEAD 2>/dev/null); \
    git diff-index --quiet HEAD -- 2>/dev/null || branch=$${branch}-dirty; \
    echo $${branch}))
BUILD_DATE     ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

VERSION_PKG := github.com/meshstor/meshstor-csi/internal/csidriver
LDFLAGS := -X $(VERSION_PKG).driverVersion=$(DRIVER_VERSION) \
           -X $(VERSION_PKG).gitCommit=$(GIT_COMMIT) \
           -X $(VERSION_PKG).buildDate=$(BUILD_DATE)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

# The directories that hold this module's Go code. Not ./...: a docs/ checkout
# beside the code is another repository, and its Go files are not this module's.
GO_PACKAGES = ./api/... ./cmd/... ./hack/... ./internal/... ./pkg/... ./test/...

# The scratch devices of `sudo make test`: the loop device the root tests
# partition, and the one md array name the root tests build in each md
# subsystem. Fixed names, never searched for: another checkout runs its tests
# at the same time by naming its own, e.g.
#   sudo make test TEST_DEVICE=/dev/loop778 TEST_MD_DEVICE=md778 TEST_MS_DEVICE=ms778
TEST_DEVICE ?= /dev/loop777
TEST_MD_DEVICE ?= md777
TEST_MS_DEVICE ?= ms777
# The loop device's backing file.
TEST_IMAGE = /tmp/meshstor-test-$(notdir $(TEST_DEVICE)).img
# The go test run shared by `sudo make test` and `make test-nonroot`.
GO_TEST = KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" \
	go test -count=1 -gcflags="all=-l" $$(go list $(GO_PACKAGES) | grep -v /spec) -coverprofile cover.out

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate ClusterRole and CustomResourceDefinition objects into config/.
	CGO_ENABLED=0 $(CONTROLLER_GEN) \
	  rbac:roleName=meshstor-csi-node,fileName=clusterrole-node.yaml \
	  crd \
	  $(addprefix paths=,$(GO_PACKAGES)) \
	  output:crd:artifacts:config=config/crd \
	  output:rbac:artifacts:config=config/rbac
	$(MAKE) helm-sync

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	CGO_ENABLED=0 $(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" $(addprefix paths=,$(GO_PACKAGES))

.PHONY: fmt
fmt: shfmt ## Run go fmt against code.
	go fmt $(GO_PACKAGES)
	$(SHFMT) --binary-next-line --list --write ./test/e2e/*.sh

.PHONY: vet
vet: ## Run go vet against code.
	go vet $(GO_PACKAGES)

.PHONY: test
test: sync-kubebuilder-tags manifests generate fmt vet setup-envtest ## Run tests.
	sysctl -w fs.inotify.max_user_instances=1024
	mdadm --stop /dev/$(TEST_MD_DEVICE) || :
	mdadm --subsys=ms --stop /dev/$(TEST_MS_DEVICE) || :
	losetup -d $(TEST_DEVICE) || :
	rm -f $(TEST_IMAGE)
	truncate -s 2G $(TEST_IMAGE)
	losetup -P $(TEST_DEVICE) $(TEST_IMAGE)
	parted $(TEST_DEVICE) mklabel gpt
	TEST_DEVICE=$(TEST_DEVICE) TEST_MD_DEVICE=$(TEST_MD_DEVICE) TEST_MS_DEVICE=$(TEST_MS_DEVICE) $(GO_TEST)
	mdadm --stop /dev/$(TEST_MD_DEVICE) || :
	mdadm --subsys=ms --stop /dev/$(TEST_MS_DEVICE) || :
	losetup -d $(TEST_DEVICE) || :
	rm -f $(TEST_IMAGE)

# What CI runs: the go test of `sudo make test` without its root setup.
.PHONY: test-nonroot
test-nonroot: setup-envtest ## Run the tests without root or a loop device; the root tests skip.
	$(GO_TEST)

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	./hack/redeploy.sh

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	./test/e2e/all.sh

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	./hack/uninstall.sh

.PHONY: lint
lint: license-check golangci-lint ## Run golangci-lint linter
	$(GOLANGCI_LINT) run $(GO_PACKAGES)

# copywrite reports a missing or outdated header without writing it
# (`bin/copywrite headers` writes them). It takes the header years from
# the git history, so a shallow clone fails it.
.PHONY: license-check
license-check: go-licenses copywrite ## Check dependency licenses and file headers without changing files.
	$(GO_LICENSES) check --include_tests $(GO_PACKAGES) \
		--allowed_licenses Apache-2.0,MIT,BSD-3-Clause,BSD-2-Clause,ISC \
		--ignore github.com/modern-go/reflect2,github.com/klauspost/compress,github.com/pierrec/lz4,golang.org/x/sys/unix,github.com/agiledragon/gomonkey/v2,github.com/cespare/xxhash/v2
	$(COPYWRITE) headers --plan

.PHONY: sync-kubebuilder-tags
sync-kubebuilder-tags: ## Sync file-level kubebuilder RBAC tags from function-level annotations.
	hack/sync-kubebuilder-tags.sh

.PHONY: helm-sync
helm-sync: yq ## Regenerate chart CRDs and RBAC rule fragments from config/.
	./hack/helm-sync.sh

.PHONY: helm-docs
helm-docs: helm-docs-bin ## Regenerate chart README.md from values.yaml annotations.
	$(HELM_DOCS) --chart-search-root charts --log-level warning

.PHONY: helm-schema
helm-schema: helm-values-schema-json-bin ## Regenerate chart values.schema.json from values.yaml annotations.
	cd charts/meshstor-csi && $(HELM_VALUES_SCHEMA_JSON) -f values.yaml --output values.schema.json --draft 7 --indent 2 --use-helm-docs --schema-root.additional-properties=false

.PHONY: helm-lint
helm-lint: ## Run helm lint against the meshstor-csi chart.
	helm lint charts/meshstor-csi --strict

.PHONY: helm-unittest
helm-unittest: ## Run helm-unittest against the meshstor-csi chart.
	@helm plugin list | grep -q unittest || helm plugin install --verify=false https://github.com/helm-unittest/helm-unittest
	helm unittest charts/meshstor-csi -f 'tests/*_test.yaml' -f 'tests/**/*_test.yaml'

.PHONY: helm-kubeconform
helm-kubeconform: kubeconform ## kubeconform against latest K8s version only (fast local feedback).
	KUBECONFORM=$(KUBECONFORM) ./test/helm/kubeconform-matrix.sh 1.33.0

.PHONY: helm-test
helm-test: helm-lint helm-unittest helm-kubeconform ## Run all fast helm tests.

.PHONY: helm-docs-check
helm-docs-check: helm-docs helm-schema ## Regenerate README.md / schema and fail if out of date.
	@if ! git diff --exit-code charts/meshstor-csi/README.md charts/meshstor-csi/values.schema.json; then \
	  echo "::error::helm-docs / helm-schema drift. Run 'make helm-docs helm-schema' and commit."; \
	  exit 1; \
	fi

.PHONY: helm-install-smoke
helm-install-smoke: ## Run helm install/uninstall smoke against the current kube-context.
	./test/helm/install-smoke.sh

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/goparted hack/goparted/main.go
	go build -o bin/meshstor-cleanup ./cmd/meshstor-cleanup/
	go build -o bin/csi-client ./cmd/csi-client/
	go build -ldflags "$(LDFLAGS)" -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet lint ## Run a csi driver from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build --platform linux/amd64 \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg DRIVER_VERSION=$(DRIVER_VERSION) \
		--build-arg BUILD_DATE=$(BUILD_DATE) \
		-t ${IMG} .

.PHONY: docker-push
docker-push: docker-build ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name meshstor-csi-builder
	$(CONTAINER_TOOL) buildx use meshstor-csi-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg DRIVER_VERSION=$(DRIVER_VERSION) \
		--build-arg BUILD_DATE=$(BUILD_DATE) \
		--tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm meshstor-csi-builder
	rm Dockerfile.cross

.PHONY: docker-test-build
docker-test-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG_TEST} test/workload-image

.PHONY: docker-test-push
docker-test-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG_TEST}

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
GO_LICENSES = $(LOCALBIN)/go-licenses
COPYWRITE = $(LOCALBIN)/copywrite
SHFMT = $(LOCALBIN)/shfmt
SETUP_ENVTEST ?= $(LOCALBIN)/setup-envtest
YQ ?= $(LOCALBIN)/yq
KUBECONFORM ?= $(LOCALBIN)/kubeconform
HELM_DOCS ?= $(LOCALBIN)/helm-docs
HELM_VALUES_SCHEMA_JSON ?= $(LOCALBIN)/helm-values-schema-json

## Tool Versions
CONTROLLER_TOOLS_VERSION ?= v0.20.1
GO_LICENSES_VERSION ?= v2.0.1
COPYWRITE_VERSION ?= v0.25.3
SHFMT_VERSION ?= v3.13.1
GOLANGCI_LINT_VERSION ?= v2.11.4
SETUP_ENVTEST_VERSION ?= latest
ENVTEST_K8S_VERSION ?= 1.34.x
YQ_VERSION ?= v4.53.2
KUBECONFORM_VERSION ?= v0.7.0
HELM_DOCS_VERSION ?= v1.14.2
HELM_VALUES_SCHEMA_JSON_VERSION ?= v2.4.0

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: go-licenses
go-licenses: $(GO_LICENSES) ## Download controller-gen locally if necessary.
$(GO_LICENSES): $(LOCALBIN)
	$(call go-install-tool,$(GO_LICENSES),github.com/google/go-licenses/v2,$(GO_LICENSES_VERSION))

.PHONY: copywrite
copywrite: $(COPYWRITE) ## Download controller-gen locally if necessary.
$(COPYWRITE): $(LOCALBIN)
	$(call go-install-tool,$(COPYWRITE),github.com/hashicorp/copywrite,$(COPYWRITE_VERSION))

.PHONY: shfmt
shfmt: $(SHFMT) ## Download controller-gen locally if necessary.
$(SHFMT): $(LOCALBIN)
	$(call go-install-tool,$(SHFMT),mvdan.cc/sh/v3/cmd/shfmt,$(SHFMT_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

.PHONY: yq
yq: $(YQ) ## Download yq locally if necessary.
$(YQ): $(LOCALBIN)
	$(call go-install-tool,$(YQ),github.com/mikefarah/yq/v4,$(YQ_VERSION))

.PHONY: kubeconform
kubeconform: $(KUBECONFORM) ## Download kubeconform locally if necessary.
$(KUBECONFORM): $(LOCALBIN)
	$(call go-install-tool,$(KUBECONFORM),github.com/yannh/kubeconform/cmd/kubeconform,$(KUBECONFORM_VERSION))

.PHONY: helm-docs-bin
helm-docs-bin: $(HELM_DOCS) ## Download helm-docs locally if necessary.
$(HELM_DOCS): $(LOCALBIN)
	$(call go-install-tool,$(HELM_DOCS),github.com/norwoodj/helm-docs/cmd/helm-docs,$(HELM_DOCS_VERSION))

.PHONY: helm-values-schema-json-bin
helm-values-schema-json-bin: $(HELM_VALUES_SCHEMA_JSON) ## Download helm-values-schema-json locally if necessary.
$(HELM_VALUES_SCHEMA_JSON): $(LOCALBIN)
	$(call go-install-tool,$(HELM_VALUES_SCHEMA_JSON),github.com/losisin/helm-values-schema-json/v2,$(HELM_VALUES_SCHEMA_JSON_VERSION))

.PHONY: setup-envtest
setup-envtest: $(SETUP_ENVTEST) ## Download setup-envtest locally if necessary.
$(SETUP_ENVTEST): $(LOCALBIN)
	@[ -f "$(SETUP_ENVTEST)-$(SETUP_ENVTEST_VERSION)" ] || { \
	set -e ;\
	echo "Downloading sigs.k8s.io/controller-runtime/tools/setup-envtest@$(SETUP_ENVTEST_VERSION)" ;\
	rm -f $(SETUP_ENVTEST) || true ;\
	GOBIN=$(LOCALBIN) GOTOOLCHAIN=auto go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(SETUP_ENVTEST_VERSION) ;\
	mv $(SETUP_ENVTEST) $(SETUP_ENVTEST)-$(SETUP_ENVTEST_VERSION) ;\
	} ;\
	ln -sf $(SETUP_ENVTEST)-$(SETUP_ENVTEST_VERSION) $(SETUP_ENVTEST)

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) || true ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $(1)-$(3) $(1)
endef

