# wavekube

Kubernetes operator for NVIDIA Aerial GPU-accelerated 5G/6G RAN.

Cloud-native gNodeB lifecycle management, security compliance, and observability — the missing platform layer between NVIDIA's Aerial SDK and production telecom deployments.

## What is this?

wavekube bridges the gap between NVIDIA's raw Aerial CUDA-Accelerated RAN SDK and production Kubernetes deployments. No one else has built this.

**Custom Resources:**
- `GNodeB` — GPU-accelerated 5G/6G base station with cuPHY configuration, GPU scheduling, RDMA, and O-RAN fronthaul
- `RANPipeline` — Signal processing pipelines built with Aerial Framework, deployed as K8s workloads
- `RANSecurityPolicy` — Image scanning, runtime monitoring, network isolation, and compliance enforcement for RAN workloads

## Quick Start

```bash
# Install CRDs
kubectl apply -f config/crd/bases/

# Deploy operator via Helm
helm install wavekube deploy/helm/wavekube/ -n wavekube-system --create-namespace

# Create a gNodeB
kubectl apply -f config/samples/gnodeb_sample.yaml

# Check status
kubectl get gnb
```

## Architecture

```
┌─────────────────────────────────────────────────┐
│                 wavekube operator                │
│                                                  │
│  ┌──────────┐  ┌────────────┐  ┌─────────────┐ │
│  │  GNodeB  │  │ RANPipeline│  │  Security   │ │
│  │Reconciler│  │ Reconciler │  │  Reconciler │ │
│  └────┬─────┘  └─────┬──────┘  └──────┬──────┘ │
└───────┼──────────────┼────────────────┼─────────┘
        │              │                │
   ┌────▼────┐   ┌────▼─────┐   ┌─────▼──────┐
   │Aerial   │   │ Aerial   │   │  Falco     │
   │CUDA RAN │   │Framework │   │  Trivy     │
   │Container│   │ Pipeline │   │  Cilium    │
   └────┬────┘   └──────────┘   └────────────┘
        │
   ┌────▼────┐
   │NVIDIA   │
   │GPU + RU │
   └─────────┘
```

## Prerequisites

- Kubernetes 1.28+
- NVIDIA GPU Operator installed
- NVIDIA Network Operator (for RDMA/GPUDirect)
- Helm 3.x

## Testing

```bash
# Every test in the module (api/ + internal/), verbose
make test-unit

# Just the GNodeB reconciler cases — a filtered subset, 8 of 51
make test-gnodeb

# Everything, with a coverage profile
make test
```

| target | runs | status |
|---|---|---|
| `test` | all packages, `-coverprofile cover.out` | 51 test functions |
| `test-unit` | `./api/... ./internal/...` | same set, verbose, no profile |
| `test-gnodeb` | `-run TestGNodeB` in `./internal/controller` | 8 of 51, by design |
| `test-integration` | `./test/integration/...` | **no suite exists** — refuses |
| `test-e2e` | `./test/e2e/...` | **no suite exists** — refuses |

`test-integration` and `test-e2e` have no suite behind them. They used to run
`go test` against a directory holding no Go files, and `go test` exits 0 on a
pattern that matches no packages — so both targets reported a pass for zero
tests. Worse, the verdict depended on a directory git cannot track: with the
empty `test/e2e` directory present the command exits 0 ("no packages to
test"), and on a fresh clone, where it does not exist, the same command exits
1 ("lstat ./test/e2e/: no such file or directory"). Both now call
`hack/require-suite.sh` first, which refuses with a message naming the missing
suite; `ALLOW_ABSENT_SUITE=1` downgrades that to a warning.

`test-unit` previously ran `-run TestGNodeB`, which matched 8 of the 48 test
functions in `./internal/controller` and none of the 3 in `./internal/buildpin`.
The filtered run is still available as `test-gnodeb`.

`make generate` does not work with the controller-gen on a current machine.
v0.22.0 writes a `zz_generated.deepcopy.go` that does not compile — it calls
`DeepCopyInto` on four types for which it generates no such method — and it
also renames the CRD output files. The committed CRDs come from an older
generator; `api/v1alpha1/zz_generated.deepcopy.go` is maintained by hand, and
`api/v1alpha1/defaults_roundtrip_test.go` asserts the deep-copy behaviour that
the generator would otherwise guarantee. Pin a known-good controller-gen
before adopting any `make generate` output.

## Continuous integration

Measured 2026-12-18, from the run logs:

| job | result | why |
|---|---|---|
| `lint` | fail | `golangci-lint-action` with `version: latest` installed 1.64.8, built with go1.24, which refuses a go-1.26.1 module at config load: exit 3 **without linting a file** |
| `test` | fail | `go: no such tool "covdata"` on the `cmd` package under `-coverprofile`; the one branch whose `go.mod` adds `toolchain go1.27.5` passes |
| `build` | skipping | `needs: [lint, test]` |
| `e2e` | skipping | `needs: [build]` |

No gate has produced a verdict on this code since the `go` directive moved to
1.26.1. All four jobs pin `go-version: "1.22"` against it. The fix for both
failures is in `.github/workflows/ci.yaml` (`go-version-file: go.mod`, and an
explicit golangci-lint version), which is not changed from here;
`internal/buildpin/workflow_goversion_test.go` records each as a known-open
entry and fails if the entry stops describing the file.

## License

Apache 2.0
