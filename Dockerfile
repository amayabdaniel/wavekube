FROM golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS builder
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
