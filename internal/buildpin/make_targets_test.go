package buildpin

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The Makefile's test targets are the repository's public claim about what can
// be run, and the README repeats them under headings. Three ways that claim was
// false, all measured before this guard existed:
//
//	test-unit         `go test ./internal/controller/... -run TestGNodeB` ran 8
//	                  of the 48 test functions in that package and none of the 3
//	                  in ./internal/buildpin — 8 of 51, under a README heading
//	                  that said "Unit tests".
//	test-integration  pointed at ./test/integration, which holds no Go files.
//	test-e2e          pointed at ./test/e2e, same.
//
// The last two have a verdict that depends on a directory git cannot track: with
// the empty directories present (a working tree that once had them) `go test
// ./test/e2e/...` prints "no packages to test" and exits 0, so the target
// PASSES; on a fresh clone the directories do not exist at all and the same
// command exits 1 with "lstat ./test/e2e/: no such file or directory". Same
// repository, same target, opposite verdicts, and the passing one is the one a
// maintainer sees locally.
//
// So each target under ./test/ must run hack/require-suite.sh first, which
// refuses on either shape with a message that says the suite was never written.
//
// These guards read files outside the Go package (Makefile, README.md, and in
// the sibling file .github/workflows/ci.yaml). Verified that `go test` does
// invalidate its cache for them: with the cache warm, editing the Makefile's
// test-unit recipe turned a cached `ok` into a FAIL without -count=1. The
// exception to watch is enumeration by `git ls-files`, whose output is not a
// file read — a path becoming tracked with no content change may not invalidate.

var (
	// A recipe line is a tab-indented line under a target. `make` targets are
	// matched at line start with a colon and no leading whitespace.
	makeTarget = regexp.MustCompile(`(?m)^([a-zA-Z0-9_.-]+):(?:[^=]|$)`)
	phonyDecl  = regexp.MustCompile(`(?m)^\.PHONY:\s*(.+)$`)
	// `make <target>` as the README writes it inside a fenced block.
	readmeMakeCall = regexp.MustCompile(`(?m)^\s*make\s+([a-zA-Z0-9_.-]+)\s*$`)
)

// makeRecipes maps each target name to its recipe lines.
func makeRecipes(t *testing.T, path string) map[string][]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	recipes := map[string][]string{}
	current := ""
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "\t") {
			if current != "" {
				recipes[current] = append(recipes[current], strings.TrimPrefix(line, "\t"))
			}
			continue
		}
		if m := makeTarget.FindStringSubmatch(line); m != nil && !strings.HasPrefix(line, ".") {
			current = m[1]
			if _, ok := recipes[current]; !ok {
				recipes[current] = nil
			}
			continue
		}
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		current = ""
	}
	return recipes
}

// TestMakeTestTargetsRunWhatTheyClaim is the Makefile half.
func TestMakeTestTargetsRunWhatTheyClaim(t *testing.T) {
	root := repoRoot(t)
	recipes := makeRecipes(t, filepath.Join(root, "Makefile"))
	if len(recipes) == 0 {
		t.Fatal("parsed zero targets out of the Makefile — the guard would pass vacuously; the recipe parse has rotted")
	}

	testTargets := 0
	for name, lines := range recipes {
		if !strings.HasPrefix(name, "test") {
			continue
		}
		testTargets++
		joined := strings.Join(lines, "\n")

		// A target whose name does not say it filters must not filter. The
		// filtered run still exists as test-gnodeb, which names its filter.
		if strings.Contains(joined, "-run ") && name == "test-unit" {
			t.Errorf("Makefile target %q carries a -run filter: it reports a pass for the subset "+
				"the filter matches while the README presents it as the unit suite. Move the "+
				"filtered run to a target whose name says what it selects.", name)
		}

		// Any target pointing into ./test/ must refuse an absent suite before
		// `go test` gets a chance to exit 0 on no packages.
		if strings.Contains(joined, "./test/") && !strings.Contains(joined, "require-suite.sh") {
			t.Errorf("Makefile target %q runs `go test` against ./test/..., where an empty or "+
				"absent directory makes go exit 0 with \"no packages to test\". It must call "+
				"hack/require-suite.sh first so a suite that does not exist cannot report a pass.", name)
		}
	}
	if testTargets == 0 {
		t.Fatal("no target whose name starts with \"test\" — either the targets were renamed (update this guard) or the repository has no test entry points at all")
	}
	t.Logf("checked %d test target(s)", testTargets)
}

// TestReadmeOnlyNamesTargetsThatExist is the documentation half. A README that
// invokes a target the Makefile does not define sends a reader to a `make: ***
// No rule to make target` — and the inverse, a renamed target the README still
// calls by its old name, is how test-unit's filter stayed invisible: the heading
// said "Unit tests" and nobody read the recipe.
func TestReadmeOnlyNamesTargetsThatExist(t *testing.T) {
	root := repoRoot(t)
	recipes := makeRecipes(t, filepath.Join(root, "Makefile"))

	// .PHONY declarations are the authoritative list of non-file targets; a
	// target with a recipe but no .PHONY line is a separate defect (an existing
	// path by that name makes make report it up to date and skip it).
	data, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	phony := map[string]bool{}
	for _, m := range phonyDecl.FindAllStringSubmatch(string(data), -1) {
		for _, n := range strings.Fields(m[1]) {
			phony[n] = true
		}
	}
	for name := range recipes {
		if !phony[name] {
			t.Errorf("Makefile target %q has a recipe but no .PHONY declaration: the day a file "+
				"or directory of that name exists, make reports it up to date and runs nothing", name)
		}
	}

	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	calls := readmeMakeCall.FindAllStringSubmatch(string(readme), -1)
	if len(calls) == 0 {
		t.Fatal("found no `make <target>` lines in README.md — the guard would pass vacuously; if the README stopped documenting commands, say so here")
	}
	for _, m := range calls {
		if _, ok := recipes[m[1]]; !ok {
			t.Errorf("README.md invokes `make %s`, which the Makefile does not define", m[1])
		}
	}
	t.Logf("checked %d `make <target>` invocation(s) in README.md against %d targets", len(calls), len(recipes))
}
