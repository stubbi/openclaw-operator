# Image URL to use all building/pushing image targets
IMG ?= ghcr.io/paperclipinc/openclaw-operator:latest

# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION = 1.31.0

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: sync-chart-crds
sync-chart-crds: manifests ## Sync CRDs from config/crd/bases/ into Helm chart templates.
	bash hack/sync-chart-crds.sh

.PHONY: sync-bundle-crds
sync-bundle-crds: manifests ## Sync CRDs from config/crd/bases/ into the OLM bundle.
	bash hack/sync-bundle-crds.sh

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet envtest test-plugin-installer test-envtest-recipe ## Run tests.
	assets="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" || { echo "failed to obtain envtest assets" >&2; exit 1; }; \
	  if [ -z "$$assets" ]; then echo "envtest returned an empty asset path" >&2; exit 1; fi; \
	  KUBEBUILDER_ASSETS="$$assets" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out && \
	  KUBEBUILDER_ASSETS="$$assets" ENVTEST_NATIVE_SIDECARS=false go test ./internal/controller/ -run '^TestControllers$$' -count=1

.PHONY: test-envtest-recipe
test-envtest-recipe: ## Verify envtest setup failures stop the test recipe.
	bash hack/test-envtest-make.sh

.PHONY: test-plugin-installer
test-plugin-installer: ## Exercise the embedded plugin installer with Node.js 22+.
	node --test test/installer/*.test.mjs

.PHONY: test-e2e
test-e2e: ## Run end-to-end tests.
# go test defaults to a 10 minute timeout for the WHOLE package. The suite
# already runs 7-8 minutes on a healthy kind runner and has exceeded 10 on a
# loaded one, where the binary is killed mid-spec and reports a goroutine dump
# instead of the spec that was slow. The budget has to leave room for the
# multi-minute pod-readiness waits these tests legitimately need.
	go test ./test/e2e/... -v -count=1 -timeout 30m

# The bundle to check. A prepared release bundle has no scorecard configuration
# of its own, so the one from the source bundle is always used.
BUNDLE_DIR ?= bundle

.PHONY: scorecard
scorecard: operator-sdk ## Run operator-sdk scorecard tests on BUNDLE_DIR.
	$(OPERATOR_SDK) scorecard "$(BUNDLE_DIR)" --config bundle/tests/scorecard/config.yaml --wait-time 120s

.PHONY: bench
bench: ## Run benchmarks for resource builders.
	go test ./internal/resources/ -bench=. -benchmem -run=^$$ -count=1

##@ Conformance

CONFORMANCE_KIND_CLUSTER ?= openclaw-conformance
CONFORMANCE_CHART ?= charts/openclaw-operator
# The newest release before HEAD. A release tag is compared with the release
# before it, not with itself.
CONFORMANCE_PRIOR_REF ?= $(shell git describe --tags --abbrev=0 --match 'v[0-9]*' HEAD^ 2>/dev/null)
CONFORMANCE_PRIOR_DIR = bin/conformance-prior-$(CONFORMANCE_PRIOR_REF)

.PHONY: conformance-kind-up
conformance-kind-up: ## Spin up a fresh kind cluster for conformance.
	kind create cluster --name $(CONFORMANCE_KIND_CLUSTER) --config hack/kind-config.yaml || true

.PHONY: conformance-kind-down
conformance-kind-down: ## Tear down the conformance kind cluster.
	kind delete cluster --name $(CONFORMANCE_KIND_CLUSTER)

.PHONY: conformance-install
conformance-install: docker-build ## Install operator + CRDs onto the conformance cluster.
	kind load docker-image $(IMG) --name $(CONFORMANCE_KIND_CLUSTER)
	$(MAKE) conformance-deploy

.PHONY: conformance-install-prior
conformance-install-prior: ## Install the previous release, built from its tag, onto a fresh conformance cluster.
	@test -n "$(CONFORMANCE_PRIOR_REF)" || { echo "::error::no release tag before HEAD; fetch the tags or set CONFORMANCE_PRIOR_REF"; exit 1; }
	@echo "previous release: $(CONFORMANCE_PRIOR_REF)"
	git archive $(CONFORMANCE_PRIOR_REF) | $(CONTAINER_TOOL) build -t openclaw-operator:$(CONFORMANCE_PRIOR_REF) -
	kind load docker-image openclaw-operator:$(CONFORMANCE_PRIOR_REF) --name $(CONFORMANCE_KIND_CLUSTER)
	mkdir -p $(CONFORMANCE_PRIOR_DIR)
	git archive $(CONFORMANCE_PRIOR_REF) charts/openclaw-operator | tar -x -C $(CONFORMANCE_PRIOR_DIR)
	$(MAKE) conformance-deploy IMG=openclaw-operator:$(CONFORMANCE_PRIOR_REF) CONFORMANCE_CHART=$(CONFORMANCE_PRIOR_DIR)/charts/openclaw-operator

.PHONY: conformance-deploy
conformance-deploy: ## Install or upgrade the chart on the conformance cluster (the image must be loaded).
	helm upgrade --install openclaw-operator $(CONFORMANCE_CHART) \
	  --namespace openclaw-system --create-namespace \
	  --set image.repository=$(shell echo $(IMG) | cut -d: -f1) \
	  --set image.tag=$(shell echo $(IMG) | cut -d: -f2) \
	  --set image.pullPolicy=IfNotPresent \
	  --wait --timeout=10m \
	  || { \
	    echo "::group::diagnostics"; \
	    kubectl get all -n openclaw-system || true; \
	    kubectl describe deploy/openclaw-operator -n openclaw-system || true; \
	    kubectl get pods -n openclaw-system -o wide || true; \
	    kubectl logs -n openclaw-system -l app.kubernetes.io/name=openclaw-operator --all-containers=true --tail=200 || true; \
	    echo "::endgroup::"; \
	    exit 1; \
	  }

.PHONY: conformance
conformance: ## Run the full conformance suite. Requires KUBECONFIG to a cluster with operator installed.
	cd test/conformance && go test -v -timeout 60m -ginkgo.v ./...

.PHONY: conformance-negative
conformance-negative: ## Run the negative (API server deny path) conformance category.
	cd test/conformance && go test -v -timeout 10m -ginkgo.v -ginkgo.focus="negative" ./...

.PHONY: conformance-idempotency
conformance-idempotency: ## Run the idempotency conformance category.
	cd test/conformance && go test -v -timeout 30m -ginkgo.v -ginkgo.focus="idempotency" ./...

.PHONY: conformance-upgrade
conformance-upgrade: docker-build ## Upgrade from the release installed by conformance-install-prior to HEAD and check running instances.
	kind load docker-image $(IMG) --name $(CONFORMANCE_KIND_CLUSTER)
	cd test/conformance && CONFORMANCE_UPGRADE_IMG=$(IMG) go test -v -timeout 60m -ginkgo.v -ginkgo.focus="upgrade-path matrix" ./...

.PHONY: conformance-gitops
conformance-gitops: ## Run the GitOps coexistence conformance category.
	cd test/conformance && go test -v -timeout 20m -ginkgo.v -ginkgo.focus="GitOps coexistence" ./...

.PHONY: conformance-failure
conformance-failure: ## Run the failure-modes conformance category.
	cd test/conformance && go test -v -timeout 20m -ginkgo.v -ginkgo.focus="failure modes" ./...

# Releases signed before the repository moved from paperclipinc to stubbi carry
# the old workflow identity, later ones the new one; accept both.
SIGNING_IDENTITY_REGEXP ?= ^https://github.com/(paperclipinc|stubbi)/openclaw-operator/.github/workflows/.*
IMAGE_NAMESPACE ?= paperclipinc

.PHONY: verify-signing
verify-signing: ## Verify the latest published release is Cosign-signed and SBOM-attested.
	@VERSION=$$(gh release view --repo stubbi/openclaw-operator --json tagName --jq .tagName) || { echo "::error::failed to resolve the latest release tag"; exit 1; }; \
	[ -n "$${VERSION}" ] || { echo "::error::latest release tag is empty"; exit 1; }; \
	IMAGE="ghcr.io/$(IMAGE_NAMESPACE)/openclaw-operator:$${VERSION}"; \
	echo "Verifying $${IMAGE}..."; \
	cosign verify "$${IMAGE}" \
	  --certificate-identity-regexp '$(SIGNING_IDENTITY_REGEXP)' \
	  --certificate-oidc-issuer https://token.actions.githubusercontent.com >/dev/null || { echo "::error::signature verification failed for $${IMAGE}"; exit 1; }; \
	echo "Verifying SBOM attestation..."; \
	cosign verify-attestation "$${IMAGE}" --type spdxjson \
	  --certificate-identity-regexp '$(SIGNING_IDENTITY_REGEXP)' \
	  --certificate-oidc-issuer https://token.actions.githubusercontent.com >/dev/null || { echo "::error::SBOM attestation verification failed for $${IMAGE}"; exit 1; }; \
	echo "OK: $${IMAGE} is signed and SBOM-attested."

.PHONY: test-verify-signing
test-verify-signing: ## Test release lookup and workflow failure handling (requires PyYAML).
	python3 hack/test-verify-signing.py

.PHONY: lint
lint: test-lint-policy ## Run golangci-lint and its policy regression checks.
	$(GOLANGCI_LINT) run

.PHONY: test-lint-policy
test-lint-policy: golangci-lint ## Verify naming and receiver checks with the repository lint config.
	bash hack/check-lint-policy.sh "$(GOLANGCI_LINT)"

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes.
	$(GOLANGCI_LINT) run --fix

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for cross-platform support.
	- $(CONTAINER_TOOL) buildx create --use
	$(CONTAINER_TOOL) buildx build --push --platform linux/amd64,linux/arm64 -t ${IMG} .

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | kubectl apply --server-side -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | kubectl delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default | kubectl apply --server-side -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/default | kubectl delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT ?= $(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)/golangci-lint
OPERATOR_SDK ?= $(LOCALBIN)/operator-sdk

## Tool Versions
KUSTOMIZE_VERSION ?= v5.3.0
CONTROLLER_TOOLS_VERSION ?= v0.17.2
ENVTEST_VERSION ?= release-0.19
GOLANGCI_LINT_VERSION ?= v2.15.0
OPERATOR_SDK_VERSION ?= v1.38.0

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): | $(LOCALBIN)
	# Use official binaries built with a supported Go toolchain, including on Go 1.25.
	# The versioned directory avoids reusing an incompatible cached v1 binary.
	curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/$(GOLANGCI_LINT_VERSION)/install.sh | sh -s -- -b "$(dir $(GOLANGCI_LINT))" $(GOLANGCI_LINT_VERSION)

.PHONY: operator-sdk
operator-sdk: $(OPERATOR_SDK) ## Download operator-sdk locally if necessary.
$(OPERATOR_SDK): $(LOCALBIN)
	@[ -f $(OPERATOR_SDK) ] || { \
	set -e; \
	OS=$$(go env GOOS); ARCH=$$(go env GOARCH); \
	echo "Downloading operator-sdk $(OPERATOR_SDK_VERSION)"; \
	curl -fsSLo $(OPERATOR_SDK) "https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_$${OS}_$${ARCH}"; \
	chmod +x $(OPERATOR_SDK); \
	}

##@ Docs generation

CRD_REF_DOCS ?= $(LOCALBIN)/crd-ref-docs
CRD_REF_DOCS_VERSION ?= v0.3.0

.PHONY: crd-ref-docs
crd-ref-docs: $(CRD_REF_DOCS) ## Download crd-ref-docs locally if necessary.
$(CRD_REF_DOCS): $(LOCALBIN)
	test -s $(LOCALBIN)/crd-ref-docs || GOBIN=$(LOCALBIN) go install github.com/elastic/crd-ref-docs@$(CRD_REF_DOCS_VERSION)

.PHONY: api-docs
api-docs: manifests crd-ref-docs ## Regenerate docs/api-reference.md from CRD types.
	$(CRD_REF_DOCS) \
	  --config docs-site/crd-ref-docs.yaml \
	  --source-path api/v1alpha1 \
	  --output-path docs/api-reference.md \
	  --renderer markdown

##@ Docs Site

.PHONY: docs-venv
docs-venv: docs-site/.venv/bin/activate ## Create the docs-site Python virtualenv
docs-site/.venv/bin/activate: docs-site/requirements.txt
	python3 -m venv docs-site/.venv
	docs-site/.venv/bin/pip install --upgrade pip
	docs-site/.venv/bin/pip install -r docs-site/requirements.txt
	touch docs-site/.venv/bin/activate

.PHONY: docs-serve
docs-serve: docs-venv ## Run the docs site locally (http://127.0.0.1:8000)
	docs-site/.venv/bin/mkdocs serve -f docs-site/mkdocs.yml

.PHONY: docs-build
docs-build: docs-venv ## Build the docs site (strict mode -- fails on broken links / warnings)
	docs-site/.venv/bin/mkdocs build --strict -f docs-site/mkdocs.yml

# go-install-tool will 'go install' any package with custom target and target version.
define go-install-tool
@[ -f $(1) ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
}
endef
