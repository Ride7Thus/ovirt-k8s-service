# Builds run in containers: the host needs only podman (or docker) and make.

ENGINE ?= $(shell command -v podman 2>/dev/null || command -v docker 2>/dev/null)
ifeq ($(ENGINE),)
$(error neither podman nor docker found in PATH)
endif

VERSION := $(shell cat VERSION)
COMMIT := $(shell git describe --always --dirty --abbrev=7 2>/dev/null || echo unknown)
BUILD_DATE := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
MODULE := github.com/Ride7Thus/ovirt-k8s-service
CMDS := ovks-server ovks-node
# the name the packages -podman and -docker run; to publish: make image IMAGE=<registry>/...
IMAGE ?= localhost/ovirt-k8s-service:$(VERSION)
# architecture of the binaries, the image and the RPMs: amd64 or arm64; that of the host when empty
GOARCH ?=

GO_IMAGE ?= docker.io/library/golang:1.27
LINT_IMAGE ?= docker.io/golangci/golangci-lint:v2.16
QEMU_IMAGE := localhost/ovirt-k8s-service-qemu
TEST_RPM_IMAGE := localhost/ovirt-k8s-service-test-rpm
HELM_IMAGE ?= docker.io/alpine/helm:3.22.2
# the oldest one an engine comes with, and the newest
PG_VERSIONS := 12 18
AUTOSCALER_VERSION := $(shell sed -n 's/^ARG AUTOSCALER_VERSION=//p' container/Containerfile)
HOST_ARCH := $(shell uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
# where the neighbours are checked out, for contracts-sync
NEIGHBOURS ?= ..
OAPI_CODEGEN := github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.9.0

# The caches: a named volume, or .cache/ with docker on Linux, where the container runs as the
# user of the host and could not write to the volume.
CACHE := ovirt-k8s-service-go-cache
ifneq ($(findstring docker,$(ENGINE)),)
ifeq ($(shell uname -s),Linux)
USER_FLAGS := --user $(shell id -u):$(shell id -g)
CACHE := $(CURDIR)/.cache
$(shell mkdir -p $(CACHE))
endif
# podman builds OCI images by default, which drop HEALTHCHECK
else
BUILD_FLAGS := --format docker
endif

LDFLAGS := -s -w -X $(MODULE)/internal/version.Version=$(VERSION) \
	-X $(MODULE)/internal/version.Commit=$(COMMIT) -X $(MODULE)/internal/version.BuildDate=$(BUILD_DATE)
TTY := $(shell [ -t 0 ] && echo -it)
# $(call run,<image>) <command>
run = $(ENGINE) run --rm $(TTY) $(USER_FLAGS) -v $(CURDIR):/work:z -v $(CACHE):/cache -w /work \
	-e HOME=/tmp -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod -e GOLANGCI_LINT_CACHE=/cache/lint \
	-e GOFLAGS=-buildvcs=false $(if $(GOARCH),-e GOARCH=$(GOARCH)) $(1)

.DEFAULT_GOAL := help
.PHONY: help check lint generate contracts-sync addons test-kubernetes fmt test test-db test-rpm build image image-tar rpm node-image test-node-image test-node-upgrade test-node-restore shell clean

help:
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | sed 's/:.*## /\t/' | column -t -s "$$(printf '\t')"

check: lint test test-db test-kubernetes ## Lint and tests, as CI runs them

# $(call generate,<directory>): the Go code of the contracts, below the directory
generate = go run $(OAPI_CODEGEN) -config api/openapi/codegen.yaml -o $(1)/api/openapi/ovks.gen.go \
		api/openapi/ovks-v1.yaml && \
	go run $(OAPI_CODEGEN) -config internal/clients/autoscaling/codegen.yaml \
		-o $(1)/internal/clients/autoscaling/autoscaling.gen.go contracts/autoscaling-v2.yaml
GENERATED := api/openapi/ovks.gen.go internal/clients/autoscaling/autoscaling.gen.go

lint: ## golangci-lint (.golangci.yml), go.mod and the generated code
	$(call run,$(LINT_IMAGE)) golangci-lint run ./...
	$(call run,$(GO_IMAGE)) go mod tidy -diff
	$(call run,$(GO_IMAGE)) sh -euc 'mkdir -p /tmp/gen/api/openapi /tmp/gen/internal/clients/autoscaling; \
		$(call generate,/tmp/gen); for f in $(GENERATED); do \
		diff -u $$f /tmp/gen/$$f || { echo "run make generate" >&2; exit 1; }; done'

generate: ## Go code of the API contracts (api/openapi, contracts)
	$(call run,$(GO_IMAGE)) sh -euc '$(call generate,.)'

contracts-sync: ## Copy the contracts of the neighbours from their repositories in ..
	cp $(NEIGHBOURS)/ovirt-autoscaling/docs/openapi/autoscaling-v2.yaml contracts/
	cd $(NEIGHBOURS)/ovirt-provider-ovn/docs/openapi && \
		cp identity-v2.yaml load-balancer-v2.yaml network-v2.yaml $(CURDIR)/contracts/
	cp $(NEIGHBOURS)/ovirt-loadbalancing-provider/docs/openapi/olb-v1.yaml contracts/
	for r in ovirt-autoscaling ovirt-provider-ovn ovirt-loadbalancing-provider; do \
		echo "$$r $$(git -C $(NEIGHBOURS)/$$r describe --always --dirty --abbrev=12 --exclude '*')"; \
	done > contracts/SOURCES

addons: ## Manifests of the CNI (internal/addons), with helm
	$(ENGINE) run --rm $(USER_FLAGS) -v $(CURDIR):/work:z -w /work --entrypoint sh $(HELM_IMAGE) hack/addons.sh

fmt: ## Format the Go code
	$(call run,$(LINT_IMAGE)) golangci-lint fmt ./...

test: ## Unit tests with the race detector
	$(call run,$(GO_IMAGE)) go test -race ./...

# built from the sources of Kubernetes, with the provider externalgrpc alone
dist/cluster-autoscaler-$(AUTOSCALER_VERSION)-%/cluster-autoscaler:
	$(ENGINE) build --platform linux/$* --target autoscaler --output type=local,dest=$(@D) -f container/Containerfile .

test-kubernetes: dist/cluster-autoscaler-$(AUTOSCALER_VERSION)-$(HOST_ARCH)/cluster-autoscaler ## Tests with a real kubeadm, Kubernetes API and cluster-autoscaler
	$(call run,-e OVKS_TEST_AUTOSCALER=/work/$< -e OVKS_TEST_KUBERNETES=/cache/kubernetes-1.37.4 $(GO_IMAGE)) sh -euc \
		'hack/kubernetes-binaries.sh /cache/kubernetes-1.37.4; go test -race -count=1 -run TestKubernetes ./internal/pki ./internal/bootstrap ./internal/addons ./internal/kube ./internal/etcd ./internal/autoscaler'

TEST_DB ?= ./internal/backups ./internal/store ./internal/bootstrap ./internal/controller ./internal/enginelog ./internal/httpapi ./internal/setup ./internal/volumes
test-db: $(PG_VERSIONS:%=test-db-%) ## Tests of the database, with PostgreSQL $(PG_VERSIONS)

# the tests share the network of a PostgreSQL that lives as long as they run
test-db-%:
	@pg=$$($(ENGINE) run -d --rm -e POSTGRES_HOST_AUTH_METHOD=trust docker.io/library/postgres:$* -c fsync=off -c max_connections=500) && \
	trap "$(ENGINE) rm -f -v $$pg > /dev/null" EXIT && \
	i=0; until $(ENGINE) exec $$pg pg_isready -q -h 127.0.0.1; do \
		i=$$((i + 1)); [ $$i -lt 60 ] || { $(ENGINE) logs $$pg; exit 1; }; sleep 0.5; done; \
	echo "PostgreSQL $*"; \
	$(call run,--network container:$$pg -e OVKS_TEST_DATABASE_URL=postgresql://postgres@127.0.0.1/postgres \
		$(GO_IMAGE)) go test -race -count=1 -timeout 20m $(TEST_DB)

build: dist/cluster-autoscaler-$(AUTOSCALER_VERSION)-$(or $(GOARCH),$(HOST_ARCH))/cluster-autoscaler ## Static binaries in dist/ (GOARCH=amd64 to cross-build)
	cp $< dist/cluster-autoscaler
	$(call run,$(GO_IMAGE)) sh -euc 'mkdir -p dist; for c in $(CMDS); do \
		CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$$c ./cmd/$$c; done'

image: ## Service image $(IMAGE)
	$(ENGINE) build $(if $(GOARCH),--platform linux/$(GOARCH)) $(BUILD_FLAGS) --build-arg APP_VERSION=$(VERSION) \
		--build-arg APP_COMMIT=$(COMMIT) --build-arg APP_BUILD_DATE=$(BUILD_DATE) \
		-t $(IMAGE) -f container/Containerfile .

image-tar: image ## The image in dist/, which `make rpm` packs as the package -image
	mkdir -p dist
	arch=$$($(ENGINE) image inspect --format '{{.Architecture}}' $(IMAGE) | sed 's/amd64/x86_64/; s/arm64/aarch64/') && \
	$(ENGINE) save -o dist/image-$$arch.tar $(IMAGE)

rpm: build ## RPMs in an EL9 container (GOARCH=amd64 for x86_64)
	$(ENGINE) run --rm -v $(CURDIR):/work:z -w /work quay.io/centos/centos:stream9 \
		packaging/rpmbuild.sh $(VERSION) $(GOARCH)

# oVirt runs on x86_64. The image boots in QEMU while it is made: with /dev/kvm it takes minutes
OS ?= rocky-9
# another release of Kubernetes than the one in node-image/versions
KUBERNETES ?=
node-image: ## The VM image of the nodes, dist/ovks-node-*.qcow2 (OS=, a file of node-image/os; KUBERNETES=)
	$(MAKE) rpm GOARCH=amd64
	$(ENGINE) build -q -t $(QEMU_IMAGE) -f node-image/Containerfile node-image
	$(ENGINE) run --rm $(if $(wildcard /dev/kvm),--device /dev/kvm) -v $(CURDIR):/work:z -v $(CACHE):/cache -w /work \
		-e KUBERNETES=$(KUBERNETES) $(QEMU_IMAGE) node-image/build.sh /cache $(VERSION) $(OS)

test-node-image: ## A cluster of two VMs from the image of `make node-image`, without the internet (OS=, KUBERNETES=)
	$(ENGINE) build -q -t $(QEMU_IMAGE) -f node-image/Containerfile node-image
	$(ENGINE) run --rm $(if $(wildcard /dev/kvm),--device /dev/kvm) -v $(CURDIR):/work:z -w /work -e KUBERNETES=$(KUBERNETES) \
		$(QEMU_IMAGE) node-image/test.sh $(OS)

test-node-upgrade: ## Another VM takes over the data of a control plane: from the image of FROM= to that of KUBERNETES= (OS=)
	$(ENGINE) build -q -t $(QEMU_IMAGE) -f node-image/Containerfile node-image
	$(ENGINE) run --rm $(if $(wildcard /dev/kvm),--device /dev/kvm) -v $(CURDIR):/work:z -w /work -e KUBERNETES=$(KUBERNETES) \
		$(QEMU_IMAGE) node-image/test-upgrade.sh $(OS) $(FROM)

test-node-restore: ## A control plane is lost with its disk, and another one starts from a backup (OS=, SEVERAL=1 as one of several, AGENT=dist/ovks-node)
	$(call run,-e GOARCH=amd64 $(GO_IMAGE)) sh -euc 'mkdir -p dist; CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o dist/snapshot ./hack/snapshot'
	$(ENGINE) build -q -t $(QEMU_IMAGE) -f node-image/Containerfile node-image
	$(ENGINE) run --rm $(if $(wildcard /dev/kvm),--device /dev/kvm) -v $(CURDIR):/work:z -w /work -e KUBERNETES=$(KUBERNETES) -e AGENT=$(AGENT) \
		$(QEMU_IMAGE) node-image/test-restore.sh $(OS) $(if $(SEVERAL),several)

# systemd and podman run in the container: it needs --privileged, and a volume for the images
test-rpm: ## The RPMs of `make image-tar rpm` on a made-up engine host
	$(ENGINE) build -q -t $(TEST_RPM_IMAGE) - < packaging/test-rpm.Containerfile
	@c=$$($(ENGINE) run -d --rm --privileged --tmpfs /run --tmpfs /tmp -v $(CURDIR):/work:ro \
		-v /var/lib/containers \
		$(TEST_RPM_IMAGE) /sbin/init) && \
	trap "$(ENGINE) rm -f -v $$c > /dev/null" EXIT && \
	$(ENGINE) exec $$c /work/packaging/test-rpm.sh $(VERSION)

shell: ## Shell in the Go container
	$(call run,$(GO_IMAGE)) bash

clean: ## Remove build output
	rm -rf dist
