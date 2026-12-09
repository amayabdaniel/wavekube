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
	// `ARG TARGETARCH=` followed by one or more non-space chars is a non-empty
	// default. `\S+` (not a single `\S`) captures the WHOLE value, so the failure
	// message quotes `ARG TARGETARCH=amd64` rather than a one-char-truncated
	// `ARG TARGETARCH=a` that an operator cannot grep for. `ARG TARGETARCH` (no
	// `=`) and `ARG TARGETARCH=` at end of line both pass: a space/newline is not `\S`.
	argTargetArchDefault = regexp.MustCompile(`(?m)^\s*ARG\s+TARGETARCH=\S+`)
	// `GOARCH=` followed by one or more literal chars (not `$`, not a space).
	// `[^$\s]+` captures the whole literal so the message quotes `GOARCH=amd64`,
	// not `GOARCH=a`. `GOARCH=${TARGETARCH}` / `GOARCH=$TARGETARCH` start with `$`
	// and pass; `GOARCH=` with nothing after it passes.
	goarchLiteral = regexp.MustCompile(`GOARCH=[^$\s]+`)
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

// TestArchGuardQuotesWholeToken pins the span FindString hands to %q in the two
// failure messages above. A single-char class (`\S` / `[^$\s]`) quotes
// "ARG TARGETARCH=a" / "GOARCH=a" for a file that actually says amd64 — a false
// claim about file content that sends an operator grepping for a string the repo
// does not contain (the guard-message-is-a-measurement class). The assertions are
// two-sided: the span must EQUAL the whole token (so it contains the real value)
// and must not be the truncated prefix. A one-sided "contains amd64" check is how
// the truncation survived the first review.
func TestArchGuardQuotesWholeToken(t *testing.T) {
	if got := argTargetArchDefault.FindString("ARG TARGETARCH=amd64\n"); got != "ARG TARGETARCH=amd64" {
		t.Errorf("argTargetArchDefault quoted %q; want the whole token \"ARG TARGETARCH=amd64\" so the message is greppable", got)
	}
	if got := goarchLiteral.FindString("RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build"); got != "GOARCH=amd64" {
		t.Errorf("goarchLiteral quoted %q; want the whole token \"GOARCH=amd64\" so the message is greppable", got)
	}
	// Predicate unchanged by widening the span: portable shapes stay excluded.
	for _, portable := range []string{"ARG TARGETARCH=\n", "ARG TARGETARCH\n"} {
		if argTargetArchDefault.MatchString(portable) {
			t.Errorf("argTargetArchDefault matched portable shape %q; it must only flag a non-empty default", portable)
		}
	}
	if goarchLiteral.MatchString("GOARCH=${TARGETARCH}") {
		t.Error("goarchLiteral matched GOARCH=${TARGETARCH}; the parameterized form must pass")
	}
}
