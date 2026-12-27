IMG ?= ratelimit-autopilot:dev
MOCK_IMG ?= ratelimit-autopilot-mockmetrics:dev

LOCALBIN ?= $(CURDIR)/bin
CHART := charts/ratelimit-autopilot

# Tool versions live in mise.toml and are pinned with checksums in mise.lock.
# Run `mise install` once; the targets below expect the tools on PATH, which
# `mise activate` (or `mise exec -- make ...`) provides.
CONTROLLER_GEN ?= controller-gen
KIND ?= kind
HELM ?= helm
KUBECTL ?= kubectl
ACTIONS_LOCK ?= gh-actions-lock

.PHONY: all
all: generate manifests test

# Rewrites .github/workflows/actions.lock. Run after changing any `uses:`.
.PHONY: actions-lock
actions-lock:
	$(ACTIONS_LOCK)

.PHONY: verify-actions-lock
verify-actions-lock:
	$(ACTIONS_LOCK) --verify

.PHONY: generate
generate:
	$(CONTROLLER_GEN) object paths="./api/..."

.PHONY: manifests
manifests:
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
helm-lint:
	$(HELM) lint --strict $(CHART)
	$(HELM) template test $(CHART) > /dev/null

.PHONY: kustomize-build
kustomize-build:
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
e2e: docker-build
	KIND=$(KIND) HELM=$(HELM) KUBECTL=$(KUBECTL) IMG=$(IMG) MOCK_IMG=$(MOCK_IMG) bash hack/e2e.sh

.PHONY: e2e-down
e2e-down:
	$(KIND) delete cluster --name ratelimit-autopilot-e2e
