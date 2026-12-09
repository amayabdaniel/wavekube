// Package buildpin holds build-time invariants that are not part of the
// controller's runtime behaviour but must not regress silently. This file is a
// test-only package (no non-test sources): it is compiled and run by
// `go test ./...` and ships nothing into the manager binary.
package buildpin

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// goVer is a Go version compared at MAJOR.MINOR granularity. Patch is deliberately
// not compared: the fleet's hardened reference shape pins the base as
// `golang:1.26-alpine@sha256:...`, which carries only major.minor in text (the
// exact build is nailed by the digest), so a patch-level comparison would reject
// the very shape this guard wants to allow. The defect this guard exists for is
// MINOR-version drift — wavekube shipped `FROM golang:1.22` under a `go 1.26`
// module directive, four minors apart — which GOTOOLCHAIN=auto papers over by
// downloading the directive's toolchain mid-build, leaving the Dockerfile's base
// pin decorative and the compiler unpinned over the network.
type goVer struct{ major, minor int }

func (v goVer) String() string { return strconv.Itoa(v.major) + "." + strconv.Itoa(v.minor) }

// olderThan reports whether v is strictly older than w at major.minor.
func (v goVer) olderThan(w goVer) bool {
	if v.major != w.major {
		return v.major < w.major
	}
	return v.minor < w.minor
}

var (
	// Captures the version token after `golang:`, stopping before any variant
	// suffix (-alpine, -bookworm) or @sha256 digest. Matches 1.22, 1.26.1, 1.26.
	fromGolang  = regexp.MustCompile(`(?m)^FROM\s+golang:([0-9]+\.[0-9]+(?:\.[0-9]+)?)`)
	goDirective = regexp.MustCompile(`(?m)^go\s+([0-9]+)\.([0-9]+)(?:\.[0-9]+)?`)
)

func parseMajorMinor(s string) (goVer, bool) {
	parts := strings.SplitN(s, ".", 3)
	if len(parts) < 2 {
		return goVer{}, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return goVer{}, false
	}
	return goVer{maj, min}, true
}

// repoRoot is the git toplevel; the guard resolves every path against it so a
// multi-module layout keeps working. git, not a filesystem walk, so enumeration
// is of the TRACKED tree — gitignored build output (bin/, vendor/) never leaks in.
func repoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("git rev-parse --show-toplevel: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// trackedDockerfiles lists tracked files whose base name is Dockerfile or
// Dockerfile.<x>. Filtering by name means this test's own source file
// (dockerfile_goversion_test.go) is never scanned, so the guard cannot match a
// version literal written inside itself — the self-finding-probe hazard is
// excluded by construction, not by an exclude list that could rot.
func trackedDockerfiles(t *testing.T, root string) []string {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		t.Fatalf("git -C %s ls-files: %v", root, err)
	}
	var files []string
	for _, p := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if p == "" {
			continue
		}
		base := filepath.Base(p)
		if base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.") {
			files = append(files, filepath.Join(root, p))
		}
	}
	return files
}

// moduleGoVersion resolves the go directive of the nearest go.mod at or above the
// Dockerfile's directory — the module that Dockerfile actually builds.
func moduleGoVersion(t *testing.T, dockerfilePath, root string) (goVer, string) {
	t.Helper()
	dir := filepath.Dir(dockerfilePath)
	for {
		gm := filepath.Join(dir, "go.mod")
		if data, err := os.ReadFile(gm); err == nil {
			m := goDirective.FindSubmatch(data)
			if m == nil {
				t.Fatalf("%s has no parseable 'go' directive", gm)
			}
			maj, _ := strconv.Atoi(string(m[1]))
			min, _ := strconv.Atoi(string(m[2]))
			return goVer{maj, min}, gm
		}
		if dir == root {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatalf("no go.mod found from %s up to repo root %s", dockerfilePath, root)
	return goVer{}, ""
}

// TestDockerfileGoBaseNotOlderThanModule asserts every golang-based builder stage
// pins a base whose major.minor is >= its module's go directive. A base older than
// the directive makes GOTOOLCHAIN=auto download the required toolchain at build
// time: the build still succeeds, but the compiler version is fetched over the
// network, unpinned by the Dockerfile. Two vacuity floors: zero Dockerfiles and
// zero golang-FROM lines each fail loudly, so the guard can never pass by finding
// nothing to check.
func TestDockerfileGoBaseNotOlderThanModule(t *testing.T) {
	root := repoRoot(t)
	dockerfiles := trackedDockerfiles(t, root)
	if len(dockerfiles) == 0 {
		t.Fatal("enumerated zero Dockerfiles under the repo root — the guard would pass vacuously; wire it to the real paths before trusting a green run")
	}

	checked := 0
	for _, df := range dockerfiles {
		data, err := os.ReadFile(df)
		if err != nil {
			t.Fatalf("read %s: %v", df, err)
		}
		m := fromGolang.FindSubmatch(data)
		if m == nil {
			continue // not a golang-based builder; nothing for this guard to assert
		}
		base, ok := parseMajorMinor(string(m[1]))
		if !ok {
			t.Fatalf("%s: cannot parse golang base version %q", df, m[1])
		}
		mod, gomod := moduleGoVersion(t, df, root)
		rel, _ := filepath.Rel(root, df)
		gmrel, _ := filepath.Rel(root, gomod)
		if base.olderThan(mod) {
			t.Errorf("%s: FROM golang:%s is older than the go directive %s in %s — "+
				"GOTOOLCHAIN=auto downloads go%s at build time and the base pin is decorative; "+
				"bump the base image to golang:%s or newer", rel, base, mod, gmrel, mod, mod)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("found Dockerfiles but none carried a 'FROM golang:<ver>' line — the guard asserted nothing; if the Go builder image was renamed, update fromGolang")
	}
}
