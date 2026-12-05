VERSION ?= $(or $(shell git tag -l --sort=v:refname | tail -1),$(shell git rev-parse --short HEAD))
GIT_COMMIT ?= $(shell git describe --match=NeVeRmAtCh --always --abbrev=7)
BUILD_TIME ?= $(shell date +"%Y-%m-%dT%H:%M:%SZ")
BRANCH ?= $(shell git rev-parse --abbrev-ref HEAD)

GOOS := $(shell go env GOHOSTOS)
GOARCH := $(shell go env GOHOSTARCH)
TARGET := kubevpn-${GOOS}-${GOARCH}
OS_ARCH := ${GOOS}/${GOARCH}

BASE := github.com/wencaiwulue/kubevpn/v2
FOLDER := ${BASE}/cmd/kubevpn
BUILD_DIR ?= ./build
OUTPUT_DIR ?= ./bin
REGISTRY ?= docker.io
NAMESPACE ?= naison
REPOSITORY ?= kubevpn
IMAGE ?= $(REGISTRY)/$(NAMESPACE)/$(REPOSITORY):$(VERSION)
IMAGE_LATEST ?= docker.io/naison/kubevpn:latest
IMAGE_GH ?= ghcr.io/kubenetworks/kubevpn:$(VERSION)
IMAGE_GH_LATEST ?= ghcr.io/kubenetworks/kubevpn:latest

# Setup the -ldflags option for go build here, interpolate the variable values
LDFLAGS=--ldflags "-s -w\
 -X ${BASE}/pkg/config.Image=${IMAGE_GH} \
 -X ${BASE}/pkg/config.Version=${VERSION} \
 -X ${BASE}/pkg/config.GitCommit=${GIT_COMMIT} \
 -X ${BASE}/pkg/config.GitHubOAuthToken=${GitHubOAuthToken} \
 -X ${FOLDER}/cmds.BuildTime=${BUILD_TIME} \
 -X ${FOLDER}/cmds.Branch=${BRANCH} \
 -X ${FOLDER}/cmds.OsArch=${OS_ARCH} \
"

GO111MODULE=on
GOPROXY=https://goproxy.cn,direct

.PHONY: all
all: kubevpn-all container

.PHONY: kubevpn-all
kubevpn-all: kubevpn-darwin-amd64 kubevpn-darwin-arm64 \
kubevpn-windows-amd64 kubevpn-windows-386 kubevpn-windows-arm64 \
kubevpn-linux-amd64 kubevpn-linux-386 kubevpn-linux-arm64

.PHONY: kubevpn
kubevpn:
	make $(TARGET)

# ---------darwin-----------
.PHONY: kubevpn-darwin-amd64
kubevpn-darwin-amd64:
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build ${LDFLAGS} -o $(OUTPUT_DIR)/kubevpn ${FOLDER}
	chmod +x $(OUTPUT_DIR)/kubevpn
.PHONY: kubevpn-darwin-arm64
kubevpn-darwin-arm64:
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ${LDFLAGS} -o $(OUTPUT_DIR)/kubevpn ${FOLDER}
	chmod +x $(OUTPUT_DIR)/kubevpn
# ---------darwin-----------

# ---------windows-----------
.PHONY: kubevpn-windows-amd64
kubevpn-windows-amd64:
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ${LDFLAGS} -o $(OUTPUT_DIR)/kubevpn.exe ${FOLDER}
.PHONY: kubevpn-windows-arm64
kubevpn-windows-arm64:
	CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build ${LDFLAGS} -o $(OUTPUT_DIR)/kubevpn.exe ${FOLDER}
.PHONY: kubevpn-windows-386
kubevpn-windows-386:
	CGO_ENABLED=0 GOOS=windows GOARCH=386 go build ${LDFLAGS} -o $(OUTPUT_DIR)/kubevpn.exe ${FOLDER}
# ---------windows-----------

# ---------linux-----------
.PHONY: kubevpn-linux-amd64
kubevpn-linux-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ${LDFLAGS} -o $(OUTPUT_DIR)/kubevpn ${FOLDER}
	chmod +x $(OUTPUT_DIR)/kubevpn
.PHONY: kubevpn-linux-arm64
kubevpn-linux-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ${LDFLAGS} -o $(OUTPUT_DIR)/kubevpn ${FOLDER}
	chmod +x $(OUTPUT_DIR)/kubevpn
.PHONY: kubevpn-linux-386
kubevpn-linux-386:
	CGO_ENABLED=0 GOOS=linux GOARCH=386 go build ${LDFLAGS} -o $(OUTPUT_DIR)/kubevpn ${FOLDER}
	chmod +x $(OUTPUT_DIR)/kubevpn
# ---------linux-----------

.PHONY: container
container:
	docker buildx build --platform linux/amd64,linux/arm64 -t ${IMAGE} -t ${IMAGE_LATEST} -t ${IMAGE_GH} -t ${IMAGE_GH_LATEST} -f $(BUILD_DIR)/Dockerfile --push .

############################ build local
.PHONY: container-local
container-local: kubevpn-linux-amd64
	docker buildx build --platform linux/amd64 -t ccr.ccs.tencentyun.com/kubevpn/kubevpn:test -f $(BUILD_DIR)/local.Dockerfile --push .

.PHONY: container-test
container-test: kubevpn-linux-amd64
	docker buildx build --platform linux/amd64 -t ${IMAGE_GH} -f $(BUILD_DIR)/test.Dockerfile --push .

.PHONY: version
version:
	go run ${BASE}/pkg/util/krew

.PHONY: gen
gen:
	go generate ./...

# gen-syncthing-assets regenerates pkg/syncthing/auto/gui.files.go from the
# syncthing release currently required in go.mod. The published syncthing
# module only ships a `noassets` stub for lib/api/auto (see the go.work
# comment and docs/23-syncthing-file-sync.md §8), so this file must be
# refreshed manually whenever the syncthing version is bumped.
# SOURCE_DATE_EPOCH is pinned to the tag's commit date for reproducible output.
SYNCTHING_VERSION ?= $(shell go list -m -f '{{.Version}}' github.com/syncthing/syncthing)
# Override to a mirror if github.com is unreachable, e.g.
#   make gen-syncthing-assets SYNCTHING_REPO=https://gitcode.com/gh_mirrors/sy/syncthing.git
SYNCTHING_REPO ?= https://github.com/syncthing/syncthing.git
.PHONY: gen-syncthing-assets
gen-syncthing-assets:
	@set -e; \
	tmp=$$(mktemp -d); \
	trap 'rm -rf "$$tmp"' EXIT; \
	echo ">> cloning $(SYNCTHING_REPO) at $(SYNCTHING_VERSION)"; \
	git clone --quiet --depth 1 --branch $(SYNCTHING_VERSION) $(SYNCTHING_REPO) $$tmp/syncthing; \
	cd $$tmp/syncthing; \
	echo ">> regenerating pkg/syncthing/auto/gui.files.go"; \
	SOURCE_DATE_EPOCH=$$(git log -1 --format=%ct HEAD) \
		go run script/genassets.go -o $(CURDIR)/pkg/syncthing/auto/gui.files.go gui

# ut runs the FULL suite, including tests that need a real Kubernetes cluster
# (and therefore a kubeconfig). Those live behind the `integration` build tag.
# The linux/macos CI jobs provision a cluster before running this.
#
# E2E_RUN is a `go test -run` regexp filter, default `.` (everything). The macOS
# CI job overrides it (e.g. E2E_RUN='^TestFunctions$') to split the two heavy
# handler e2e suites across separate minikube clusters — halving each cluster's
# sustained load so its apiserver does not degrade under the ~90m single run.
# See docs/43-macos-ci-apiserver-flakiness.md.
E2E_RUN ?= .
.PHONY: ut
ut:
	go test -p=1 -v -tags=integration -timeout=180m ${LDFLAGS} -coverprofile=coverage.txt -coverpkg=./... -run '${E2E_RUN}' ./...

# ut-no-cluster runs ONLY the tests that need no kubeconfig / real cluster, i.e.
# everything NOT behind the `integration` build tag. Used by the Windows CI job,
# which has no Kubernetes cluster available.
.PHONY: ut-no-cluster
ut-no-cluster:
	go test -p=1 -v -timeout=60m ${LDFLAGS} ./...

# ut-compile type-checks the WHOLE tree, INCLUDING integration-tagged test files,
# without running anything or needing a cluster. `go test` / `ut-no-cluster` never
# compile `//go:build integration` files, so signature/identifier breakage in them
# (which fails the cluster-only `ut`) can otherwise go unnoticed. Run as a fast gate
# in CI before the heavy `ut`.
.PHONY: ut-compile
ut-compile:
	go build ./...
	go vet -tags=integration ./...

# ut-tun runs ONLY the tests behind the `tun` build tag — those that need
# CAP_NET_ADMIN (TUN device creation / route manipulation). Run as root:
#   sudo -E env PATH="$PATH" make ut-tun
.PHONY: ut-tun
ut-tun:
	go test -p=1 -v -tags=tun -timeout=30m ${LDFLAGS} ./pkg/...

.PHONY: cover
cover: ut
	go tool cover -html=coverage.txt