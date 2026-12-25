# kube-apiserver for the envtest suites, the newest supported version.
# test-1.35 and test-1.36 cover the older ones.
ENVTEST_K8S_VERSION ?= 1.37.x

# The version make *-image stamps into the binaries, and make bundle into the
# image tags; GoReleaser passes its own.
VERSION ?= $(shell git describe --tags --always --dirty)
GORELEASER_VERSION ?= v2.20.6

OPERATOR_IMAGE ?= qumine/operator:dev
IMAGE_ARCH ?= $(shell docker version --format '{{.Server.Arch}}')

CHART := charts/operator
GENERATED := $(CHART)/crds $(CHART)/files ':(glob)api/qumine/**/zz_generated.*.go' config/rbac/role.yaml
.PHONY: all generate manifests vet lint test test-compat verify operator-build operator-image operator-run operator-deploy bundle goreleaser release-snapshot
all: generate manifests vet test
generate:
	go tool controller-gen object:headerFile=api/hack/boilerplate.go.txt paths=./api/qumine/...
manifests:
	go tool controller-gen crd paths=./api/qumine/... output:crd:artifacts:config=$(CHART)/crds
	go tool controller-gen rbac:roleName=qumine-operator paths=./cmd/operator output:rbac:artifacts:config=config/rbac
	mkdir -p $(CHART)/files
	cp config/rbac/*.yaml config/policy/*.yaml $(CHART)/files/
vet:
	go vet ./...
	go vet -tags e2e ./test/e2e
lint:
	golangci-lint fmt --diff ./...
	golangci-lint run ./...

# The full suite runs once, with the race detector. Only packages that start
# a Kubernetes API server repeat on the other supported versions, without it.
TEST_PACKAGES := ./...
TEST_FLAGS := -race
test-compat: TEST_PACKAGES := ./api/test ./scenario/...
test-compat: TEST_FLAGS :=
.PHONY: test-1.35 test-1.36
test-1.35 test-1.36:
	$(MAKE) test-compat ENVTEST_K8S_VERSION=$(@:test-%=%).x

# Without assets the envtest suites skip, so finding them must succeed first.
# The detector makes client-go panic when a test changes a cached object.
test test-compat:
	assets="$$(go tool setup-envtest use '$(ENVTEST_K8S_VERSION)$(ENVTEST_VERSION_SUFFIX)' -p path)" && test -n "$$assets" && \
		echo "Using envtest binaries from $$assets" && \
		KUBEBUILDER_ASSETS="$$assets" KUBE_CACHE_MUTATION_DETECTOR=true go test $(TEST_FLAGS) -count=1 $(TEST_PACKAGES)

verify: generate manifests ## Fail when generated files differ from the committed ones.
	git diff --exit-code -- $(GENERATED)
	@untracked="$$(git ls-files --others --exclude-standard -- $(GENERATED))"; \
		if [ -n "$$untracked" ]; then echo "untracked generated files:"; echo "$$untracked"; exit 1; fi

operator-build:
	go build -o bin/operator ./cmd/operator

.PHONY: operator-binary
operator-binary:
	arch="$(IMAGE_ARCH)"; test -n "$$arch" || { echo "set IMAGE_ARCH: the Docker daemon's architecture is unknown" >&2; exit 1; }; \
	CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o bin/linux/$$arch/operator ./cmd/operator

operator-image: operator-binary
	docker build -f Dockerfile --platform linux/$(IMAGE_ARCH) -t $(OPERATOR_IMAGE) bin

operator-run: ## Against the current kubeconfig context, without leader election.
	go run ./cmd/operator --leader-elect=false --operator-namespace=qumine-system --operator-image=$(OPERATOR_IMAGE)

operator-deploy:
	kubectl apply --server-side -f $(CHART)/crds/
	kubectl apply --server-side -k config

bundle:
	mkdir -p bin/release
	cat $(CHART)/crds/*.yaml > bin/release/qumine-crds.yaml
	printf '%s\n' 'resources: [../../config]' 'images:' \
		'- {name: qumine/operator, newName: ghcr.io/qumine/operator, newTag: "$(VERSION:v%=%)"}' > bin/release/kustomization.yaml
	kubectl kustomize bin/release > bin/release/workload.yaml
	{ cat bin/release/qumine-crds.yaml; echo ---; cat bin/release/workload.yaml; } > bin/release/qumine-install.yaml

goreleaser: ## GoReleaser $(GORELEASER_VERSION) in bin/.
	GOBIN=$(CURDIR)/bin go install github.com/goreleaser/goreleaser/v2@$(GORELEASER_VERSION)

# GoReleaser leaves a release's extra files where they are, so the bundle and
# chart are copied beside the snapshot's checksums.txt.
release-snapshot: goreleaser chart ## What a release builds, into dist/. Nothing is pushed or published.
	bin/goreleaser check
	bin/goreleaser release --snapshot --clean
	$(MAKE) verify-snapshot

.PHONY: verify-release-files verify-snapshot
verify-release-files:
	@set -eu; version=$$(awk '/^version:/ {print $$2}' $(CHART)/Chart.yaml); \
		for file in bin/release/qumine-crds.yaml bin/release/qumine-install.yaml "bin/qumine-operator-$$version.tgz"; do \
			awk '{print $$2}' dist/checksums.txt | grep -Fx "$${file##*/}" >/dev/null; \
			cp "$$file" dist/; \
		done
	cd dist && shasum -a 256 -c checksums.txt

verify-snapshot: verify-release-files
	@set -eu; version=$$(jq -er .version dist/metadata.json); \
		native=$$(docker version --format '{{.Server.Arch}}'); \
		for arch in amd64 arm64; do \
			image="ghcr.io/qumine/operator:$$version-$$arch"; \
			test "$$(docker image inspect --format '{{.Os}}/{{.Architecture}} {{.Config.User}}' "$$image")" = "linux/$$arch 65532:65532"; \
			if [ "$$arch" = "$$native" ]; then \
				actual=$$(docker run --rm --pull=never --network=none --read-only --cap-drop=ALL \
					--security-opt=no-new-privileges "$$image" --version); \
				test "$$actual" = "$$version"; \
			fi; \
		done

HELM ?= helm
# Offline Helm defaults to the Kubernetes version it was built with.
CHART_KUBE_VERSIONS := 1.35.0 1.36.0 1.37.0
TEMPLATE = $(HELM) template test $(CHART) --kube-version $(firstword $(CHART_KUBE_VERSIONS))
.PHONY: chart package-chart
chart:
	$(HELM) lint --strict $(CHART)
	@set -e; for kube in $(CHART_KUBE_VERSIONS); do \
		echo "Rendering $(CHART) for Kubernetes $$kube"; \
		$(HELM) template test $(CHART) --kube-version "$$kube" --include-crds >/dev/null; \
	done
	@if $(HELM) template test $(CHART) --kube-version 1.34.99 >/dev/null 2>&1; then \
		echo "chart accepted Kubernetes 1.34"; exit 1; \
	fi
	@out=$$($(TEMPLATE)) && ! echo "$$out" | grep -q 'gateway.qumine.io'
	@out=$$($(TEMPLATE) --set gateway.enabled=true) && echo "$$out" | grep -q 'gateway.qumine.io'
	@version="$$(awk '/^appVersion:/ {gsub(/"/,"",$$2); print $$2}' $(CHART)/Chart.yaml)"; \
		out=$$($(TEMPLATE)) && \
		echo "$$out" | grep -F 'image: "ghcr.io/qumine/operator:'"$$version"'"' >/dev/null
	@out=$$($(TEMPLATE) --set image.repository=local/test --set image.tag=dev --set 'imagePullSecrets[0].name=demo-pull') && \
		echo "$$out" | grep -F 'image: "local/test:dev"' >/dev/null && echo "$$out" | grep -F 'name: demo-pull' >/dev/null
	$(MAKE) package-chart

# Release CI already validated the chart on this tag.
package-chart:
	mkdir -p bin
	$(HELM) package $(CHART) -d bin
