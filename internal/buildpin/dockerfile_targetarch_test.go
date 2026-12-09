package buildpin

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// This guard enforces the arch-portability invariant behind the fleet clone
// onto arm64 hardware (a DGX Spark, GB10): no tracked Dockerfile may hardcode a
// CPU architecture into the Go builder stage. Two shapes are forbidden:
//
//	ARG TARGETARCH=amd64     a non-empty default forces that arch on any build
//	                         frontend that does not inject TARGETARCH (a
//	                         non-BuildKit `docker build`), so the binary is
//	                         built for amd64 regardless of the host.
//	GOARCH=amd64 (literal)   pins the build arch directly, ignoring TARGETARCH.
//
// The portable shapes the guard allows:
//
//	ARG TARGETARCH           no default; empty when the frontend omits it
//	ARG TARGETARCH=          empty default; `go build` falls back to host arch
//	GOARCH=${TARGETARCH}     threads the injected (or empty) value through
//
// Measured at the Go level (go1.27.1 darwin/arm64): an empty GOARCH produces a
// host-arch binary byte-identical to an omitted GOARCH, while GOARCH=amd64
// produces an x86-64 binary. The container image itself was not built here.
var (
	// `ARG TARGETARCH=` followed by any non-space char is a non-empty default.
	// `ARG TARGETARCH` (no `=`) and `ARG TARGETARCH=` at end of line both pass:
	// the char class deliberately does not match the newline after a bare `=`.
	argTargetArchDefault = regexp.MustCompile(`(?m)^\s*ARG\s+TARGETARCH=\S`)
	// `GOARCH=` followed by a literal char (not `$`, not a space, not EOL).
	// `GOARCH=${TARGETARCH}` and `GOARCH=$TARGETARCH` start with `$` and pass;
	// `GOARCH=` with nothing after it passes.
	goarchLiteral = regexp.MustCompile(`GOARCH=[^$\s]`)
	// The ARG declaration is the surface this guard protects. Matching it (not a
	// bare "TARGETARCH" substring) keeps a stale comment mention from satisfying
	// the vacuity floor: a `#`-prefixed line never matches `^\s*ARG`.
	argTargetArchDecl = regexp.MustCompile(`(?m)^\s*ARG\s+TARGETARCH\b`)
)

// TestDockerfileDoesNotHardcodeArch asserts no tracked Dockerfile pins the Go
// build architecture to a literal. A hardcoded arch builds the wrong-arch
// binary into the multi-arch runtime base on any host that does not match the
// literal, producing a green build that exec-format-errors at container start.
// Vacuity floors: zero Dockerfiles, and zero Dockerfiles declaring the
// TARGETARCH ARG, each fail loudly so the guard cannot pass by matching nothing.
func TestDockerfileDoesNotHardcodeArch(t *testing.T) {
	root := repoRoot(t)
	dockerfiles := trackedDockerfiles(t, root)
	if len(dockerfiles) == 0 {
		t.Fatal("enumerated zero Dockerfiles under the repo root — the guard would pass vacuously; wire it to the real paths before trusting a green run")
	}

	sawTargetArchArg := 0
	for _, df := range dockerfiles {
		data, err := os.ReadFile(df)
		if err != nil {
			t.Fatalf("read %s: %v", df, err)
		}
		rel, _ := filepath.Rel(root, df)
		text := string(data)

		if argTargetArchDecl.MatchString(text) {
			sawTargetArchArg++
		}
		if m := argTargetArchDefault.FindString(text); m != "" {
			t.Errorf("%s: %q hardcodes a build architecture; use `ARG TARGETARCH=` "+
				"(empty default) so a non-BuildKit build falls back to the host arch "+
				"and buildx still injects the platform value", rel, strings.TrimSpace(m))
		}
		if m := goarchLiteral.FindString(text); m != "" {
			t.Errorf("%s: %q pins GOARCH to a literal architecture; use "+
				"GOARCH=${TARGETARCH} so the build follows the target/host platform", rel, m)
		}
	}
	if sawTargetArchArg == 0 {
		t.Fatal("no tracked Dockerfile declares `ARG TARGETARCH` — the builder's arch parameterization is gone (or the pattern rotted) and the catches above would pass vacuously; restore TARGETARCH threading or update this guard")
	}
}
