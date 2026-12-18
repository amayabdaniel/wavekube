IMG ?= ghcr.io/amayabdaniel/wavekube:latest

.PHONY: all
all: test build

## Build
.PHONY: build
build:
	go build -o bin/manager cmd/main.go

.PHONY: run
run:
	go run cmd/main.go

.PHONY: docker-build
docker-build:
	docker build -t $(IMG) .

.PHONY: docker-push
docker-push:
	docker push $(IMG)

## Test
#
# `go test <pattern>` exits 0 when the pattern matches no packages, printing
# only "no packages to test". test-integration and test-e2e both pointed at
# directories that hold no Go files -- test/ is not even tracked, so a fresh
# clone does not have it -- and so both reported a pass for zero tests, as did
# the CI e2e job, which stands up a kind cluster before calling one of them.
# hack/require-suite.sh refuses instead; ALLOW_ABSENT_SUITE=1 downgrades the
# refusal to a warning for anyone who needs the old behaviour.
#
# test-unit carried `-run TestGNodeB`, which matched 8 of the 48 test functions
# in ./internal/controller and none of the 3 in ./internal/buildpin -- 8 of 51
# under a target the README called "Unit tests". The filtered run is still here
# as test-gnodeb, under a name that says what it filters to.
.PHONY: test
test:
	go test ./... -coverprofile cover.out

.PHONY: test-unit
test-unit:
	go test ./api/... ./internal/... -v

.PHONY: test-gnodeb
test-gnodeb:
	go test ./internal/controller/... -v -run TestGNodeB

.PHONY: test-integration
test-integration:
	./hack/require-suite.sh ./test/integration integration "The suite was never written; nothing in this repository sets up envtest either (the ENVTEST_K8S_VERSION variable that implied it had no consumer and is gone)."
	go test ./test/integration/... -v -tags=integration

.PHONY: test-e2e
test-e2e:
	./hack/require-suite.sh ./test/e2e e2e "The suite was never written. kind-setup stands up a cluster and the CI e2e job stands up another, both for a target that runs nothing -- removing that job is a .github change and is yours to make."
	go test ./test/e2e/... -v -tags=e2e -timeout 10m

## Install/Deploy
.PHONY: install
install:
	kubectl apply -f config/crd/bases/

.PHONY: uninstall
uninstall:
	kubectl delete -f config/crd/bases/

.PHONY: deploy
deploy:
	helm upgrade --install wavekube deploy/helm/wavekube/ -n wavekube-system --create-namespace

.PHONY: undeploy
undeploy:
	helm uninstall wavekube -n wavekube-system

## Dev tools
.PHONY: lint
lint:
	golangci-lint run

.PHONY: fmt
fmt:
	go fmt ./...

.PHONY: vet
vet:
	go vet ./...

.PHONY: generate
# NOTE: api/v1alpha1/zz_generated.deepcopy.go is kept gofmt-canonical (ecf51c1);
# the `gofmt -w ./api` step below canonicalises whatever controller-gen emits so a
# generator that produces condensed single-line control flow can't reintroduce
# drift. Round-trip verified: after `make generate`, `gofmt -l ./api` is empty.
# crd:allowDangerousTypes=true is REQUIRED — the API intentionally uses float64
# (RANMetrics throughput/BLER, RANSecurityPolicy MaxCVSSScore) and the committed
# CRDs already carry them as `type: number`; controller-gen v0.16+ refuses floats
# without this flag and the CRD step halts.
# controller-gen version bind (worth knowing before treating a generate diff as
# real drift): v0.15.x won't COMPILE under Go 1.26 (its x/tools dep is too old),
# while v0.22 builds but emits a leaner deepcopy and empty-group CRD filenames
# (`_gnodebs.yaml`) — so a `make generate` diff may be generator-version drift,
# not a source change. Pin a known-good controller-gen before adopting its output.
generate:
	controller-gen object paths="./api/..."
	gofmt -w ./api
	controller-gen crd:allowDangerousTypes=true paths="./api/..." output:crd:artifacts:config=config/crd/bases

.PHONY: kind-setup
kind-setup:
	kind create cluster --name wavekube-dev
	kubectl apply -f https://raw.githubusercontent.com/NVIDIA/k8s-device-plugin/v0.15.0/deployments/static/nvidia-device-plugin.yml || true

.PHONY: kind-teardown
kind-teardown:
	kind delete cluster --name wavekube-dev
