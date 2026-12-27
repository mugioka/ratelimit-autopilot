IMG ?= ratelimit-autopilot:dev
MOCK_IMG ?= ratelimit-autopilot-mockmetrics:dev

LOCALBIN ?= $(CURDIR)/bin
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
KIND ?= $(LOCALBIN)/kind
HELM ?= $(LOCALBIN)/helm
KUBECTL ?= $(LOCALBIN)/kubectl
ACTIONS_LOCK ?= $(LOCALBIN)/gh-actions-lock
CHART := charts/ratelimit-autopilot

# Every tool is pinned so local runs and CI use identical binaries.
CONTROLLER_TOOLS_VERSION ?= v0.23.0
KIND_VERSION ?= v0.33.0
HELM_VERSION ?= v4.3.3
# Matches the kindest/node image in test/e2e/kind.yaml.
KUBECTL_VERSION ?= v1.37.4
ACTIONS_LOCK_VERSION ?= v0.5.1
GOOS := $(shell go env GOOS)
GOARCH := $(shell go env GOARCH)

.PHONY: all
all: generate manifests test

$(LOCALBIN):
	mkdir -p $(LOCALBIN)

$(CONTROLLER_GEN): | $(LOCALBIN)
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

$(KIND): | $(LOCALBIN)
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/kind@$(KIND_VERSION)

$(HELM): | $(LOCALBIN)
	GOBIN=$(LOCALBIN) go install helm.sh/helm/v4/cmd/helm@$(HELM_VERSION)

$(ACTIONS_LOCK): | $(LOCALBIN)
	GOBIN=$(LOCALBIN) go install github.com/github/gh-actions-lock/cmd/gh-actions-lock@$(ACTIONS_LOCK_VERSION)

# kubectl is not go-installable; verify the download against the published checksum.
$(KUBECTL): | $(LOCALBIN)
	curl -fsSLo $(KUBECTL).tmp https://dl.k8s.io/release/$(KUBECTL_VERSION)/bin/$(GOOS)/$(GOARCH)/kubectl
	echo "$$(curl -fsSL https://dl.k8s.io/release/$(KUBECTL_VERSION)/bin/$(GOOS)/$(GOARCH)/kubectl.sha256)  $(KUBECTL).tmp" | shasum -a 256 -c -
	install -m 0755 $(KUBECTL).tmp $(KUBECTL)
	rm $(KUBECTL).tmp

.PHONY: tools
tools: $(CONTROLLER_GEN) $(KIND) $(HELM) $(KUBECTL) $(ACTIONS_LOCK)

# Rewrites .github/workflows/actions.lock. Run after changing any `uses:`.
.PHONY: actions-lock
actions-lock: $(ACTIONS_LOCK)
	$(ACTIONS_LOCK)

.PHONY: verify-actions-lock
verify-actions-lock: $(ACTIONS_LOCK)
	$(ACTIONS_LOCK) --verify

.PHONY: generate
generate: $(CONTROLLER_GEN)
	$(CONTROLLER_GEN) object paths="./api/..."

.PHONY: manifests
manifests: $(CONTROLLER_GEN)
	$(CONTROLLER_GEN) crd rbac:roleName=ratelimit-autopilot paths="./..." \
		output:crd:artifacts:config=config/crd output:rbac:artifacts:config=config/rbac
	cp config/crd/ratelimit-autopilot.mugioka.github.io_ratelimitconfigs.yaml $(CHART)/crds/
	cp config/rbac/role.yaml $(CHART)/files/role.yaml

.PHONY: verify-generated
verify-generated: generate manifests
	@out=$$(git status --porcelain -- api config $(CHART)); \
	if [ -n "$$out" ]; then echo "generated files are stale:"; echo "$$out"; exit 1; fi

.PHONY: fmt vet test
fmt:
	go fmt ./...
vet:
	go vet ./...
	go vet -tags e2e ./test/e2e/...
test:
	go test ./... -race -count=1

.PHONY: helm-lint
helm-lint: $(HELM)
	$(HELM) lint --strict $(CHART)
	$(HELM) template test $(CHART) > /dev/null

.PHONY: kustomize-build
kustomize-build: $(KUBECTL)
	$(KUBECTL) kustomize config/default > /dev/null

.PHONY: build
build:
	go build -o $(LOCALBIN)/manager ./cmd/manager

.PHONY: docker-build
docker-build:
	docker build --provenance=false -t $(IMG) .
	docker build --provenance=false -t $(MOCK_IMG) -f test/mockmetrics/Dockerfile .

# The e2e suite uses its own kubeconfig file so it can never touch the
# contexts in ~/.kube/config.
.PHONY: e2e
e2e: $(KIND) $(HELM) $(KUBECTL) docker-build
	KIND=$(KIND) HELM=$(HELM) KUBECTL=$(KUBECTL) IMG=$(IMG) MOCK_IMG=$(MOCK_IMG) bash hack/e2e.sh

.PHONY: e2e-down
e2e-down: $(KIND)
	$(KIND) delete cluster --name ratelimit-autopilot-e2e
