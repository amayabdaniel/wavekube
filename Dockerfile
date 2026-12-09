FROM golang:1.26.1@sha256:cd78d88e00afadbedd272f977d375a6247455f3a4b1178f8ae8bbcb201743a8a AS builder
# TARGETARCH is provided automatically by BuildKit (e.g. amd64, arm64).
# With no default, a frontend that does not inject it (a non-BuildKit
# `docker build`) leaves GOARCH empty and `go build` targets the host
# arch, instead of forcing amd64 and emitting an x86-64 binary on arm64.
ARG TARGETARCH=
WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY api/ api/
COPY internal/ internal/
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -a -o manager cmd/main.go

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/manager .
USER 65532:65532
ENTRYPOINT ["/manager"]
