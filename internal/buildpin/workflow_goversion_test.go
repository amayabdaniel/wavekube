package buildpin

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The sibling surface of TestDockerfileGoBaseNotOlderThanModule. That guard
// exists because wavekube shipped `FROM golang:1.22` under a `go 1.26` module
// directive; the sweep that found it read Dockerfiles and stopped there. The CI
// workflow pins a Go version too — four times — and was never looked at.
//
// Measured on .github/workflows/ci.yaml at the time this guard was written
// (read only; the workflow is not modified here):
//
//	lint, test, build, e2e   go-version: "1.22"   against go 1.26.1 in go.mod
//
// What that costs, from the run logs rather than from reasoning:
//
//	test   `go test ./... -coverprofile cover.out` fails on the cmd package with
//	       `go: no such tool "covdata"`, then make exits 1. The same job PASSES
//	       on deps/toolchain-and-module-cves, the one branch whose go.mod adds
//	       `toolchain go1.27.5` — so the resolved toolchain is the variable.
//	lint   golangci-lint-action v6 with `version: latest` installed 1.64.8,
//	       which is built with go1.24 and refuses the module outright:
//	       "can't load config: the Go language version (go1.24) used to build
//	       golangci-lint is lower than the targeted Go version (1.26.1)",
//	       exit code 3. It has therefore never linted a single file here.
//	build  skipping — needs [lint, test]
//	e2e    skipping — needs [build]
//
// So no gate in this repository has produced a verdict on the code since the go
// directive moved to 1.26.1; the last three runs on main are all failures.
//
// Both findings live in .github/, which is not touched without the owner's say,
// so each is recorded as a known-open entry below rather than fixed. An entry
// that stops matching the workflow FAILS: the exemption cannot outlive the bug
// it documents, and the day the pin is fixed this guard says so.

var (
	// `go-version: "1.22"` / `go-version: 1.22` / single quotes, with the
	// version captured. go-version-file is matched separately: it points at
	// go.mod and is correct by construction, so it is a covered shape, not a
	// finding.
	setupGoVersion     = regexp.MustCompile(`(?m)^\s*go-version:\s*["']?([0-9]+\.[0-9]+(?:\.[0-9]+)?)["']?\s*$`)
	setupGoVersionFile = regexp.MustCompile(`(?m)^\s*go-version-file:\s*\S+`)
	setupGoUses        = regexp.MustCompile(`actions/setup-go@`)
	golangciFloating   = regexp.MustCompile(`(?m)^\s*version:\s*latest\s*$`)
)

// knownOpen records a drift this guard has measured and cannot fix from here.
// `want` is the exact token expected to still be present; when it is gone the
// entry is stale and the test fails.
type knownOpen struct {
	file   string
	want   string
	count  int
	reason string
}

var knownWorkflowDrift = []knownOpen{
	{
		file:  ".github/workflows/ci.yaml",
		want:  `go-version: "1.22"`,
		count: 4,
		reason: "four jobs pin go-version 1.22 against the go 1.26.1 directive; the test job " +
			"dies on `go: no such tool \"covdata\"`. Fix is go-version-file: go.mod, in .github/.",
	},
	{
		file:  ".github/workflows/ci.yaml",
		want:  "version: latest",
		count: 1,
		reason: "golangci-lint-action version: latest resolved to 1.64.8, built with go1.24, " +
			"which refuses a go-1.26.1 module at config load and exits 3 without linting. " +
			"Fix is an explicit compatible version, in .github/.",
	},
}

// trackedWorkflows lists tracked files under .github/workflows. Tracked, not
// globbed off disk, so a local experiment file cannot make the guard fail and a
// deleted-but-committed one cannot make it pass.
func trackedWorkflows(t *testing.T, root string) []string {
	t.Helper()
	out := gitLsFiles(t, root)
	var files []string
	for _, p := range out {
		if !strings.HasPrefix(p, ".github/workflows/") {
			continue
		}
		if ext := filepath.Ext(p); ext == ".yml" || ext == ".yaml" {
			files = append(files, p)
		}
	}
	return files
}

// TestWorkflowGoVersionNotOlderThanModule compares every go-version pin in the
// tracked workflows against the module's go directive. A pin older than the
// directive makes the job's Go a different Go from the one the module declares,
// which GOTOOLCHAIN resolves at run time — the same decorative-pin defect the
// Dockerfile guard was written for, one file over.
func TestWorkflowGoVersionNotOlderThanModule(t *testing.T) {
	root := repoRoot(t)
	workflows := trackedWorkflows(t, root)
	if len(workflows) == 0 {
		t.Fatal("enumerated zero tracked workflow files — the guard would pass vacuously; if CI moved, point trackedWorkflows at where it went")
	}

	mod, gomod := moduleGoVersion(t, filepath.Join(root, "go.mod"), root)
	gmrel, _ := filepath.Rel(root, gomod)

	pins := 0
	sawSetupGo := 0
	for _, rel := range workflows {
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		text := string(data)
		if setupGoUses.MatchString(text) {
			sawSetupGo++
		}
		for _, m := range setupGoVersion.FindAllStringSubmatch(text, -1) {
			pins++
			pin, ok := parseMajorMinor(m[1])
			if !ok {
				t.Fatalf("%s: cannot parse go-version %q", rel, m[1])
			}
			if !pin.olderThan(mod) {
				continue
			}
			finding := fmt.Sprintf("go-version: %q", m[1])
			if excused(t, root, rel, finding) {
				continue
			}
			t.Errorf("%s: go-version %s is older than the go directive %s in %s — "+
				"the job's toolchain is resolved at run time instead of pinned, and this is "+
				"what breaks `go test -coverprofile` with `no such tool \"covdata\"`; "+
				"use go-version-file: %s so the two cannot drift", rel, pin, mod, gmrel, gmrel)
		}
		pins += len(setupGoVersionFile.FindAllString(text, -1))
	}

	if sawSetupGo == 0 {
		t.Fatal("no tracked workflow uses actions/setup-go — either CI no longer installs Go (and this guard asserts nothing) or the action was renamed; update setupGoUses")
	}
	if pins == 0 {
		t.Fatalf("%d workflow(s) use actions/setup-go but none declares go-version or go-version-file: an unpinned setup-go takes the newest Go, which drifts the other way and just as silently", sawSetupGo)
	}
	t.Logf("checked %d Go version pin(s) across %d workflow file(s) against %s", pins, len(workflows), mod)
}

// TestGolangciLintIsNotPinnedToLatest names the second measured gate failure.
// `version: latest` is not a pin: it resolves to whatever release exists on the
// day the job runs, and a release built with an older Go than the module targets
// refuses the module instead of linting it.
func TestGolangciLintIsNotPinnedToLatest(t *testing.T) {
	root := repoRoot(t)
	workflows := trackedWorkflows(t, root)
	if len(workflows) == 0 {
		t.Fatal("enumerated zero tracked workflow files — the guard would pass vacuously")
	}
	for _, rel := range workflows {
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if !golangciFloating.MatchString(string(data)) {
			continue
		}
		if excused(t, root, rel, "version: latest") {
			continue
		}
		t.Errorf("%s pins a tool to `version: latest`; a floating version can stop being "+
			"compatible with the module without anything in this repository changing, and the "+
			"resulting exit code is indistinguishable in the checks UI from a real finding", rel)
	}
}

// excused reports whether (file, token) is a recorded known-open entry AND the
// token is still present in the file the entry names, in the count it claims.
// A stale entry fails here rather than silently excusing nothing.
func excused(t *testing.T, root, rel, token string) bool {
	t.Helper()
	for _, k := range knownWorkflowDrift {
		if k.file != rel || k.want != token {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, k.file))
		if err != nil {
			t.Errorf("known-open entry names %s, which cannot be read: %v", k.file, err)
			return false
		}
		got := strings.Count(string(data), k.want)
		if got != k.count {
			t.Errorf("known-open entry for %s expects %d occurrence(s) of %q and the file has %d — "+
				"the exemption no longer describes the file. If this was fixed, delete the entry; "+
				"if it changed shape, re-measure it. Reason on record: %s",
				k.file, k.count, k.want, got, k.reason)
			return false
		}
		t.Logf("known-open (not fixed here, lives in .github/): %s — %s", k.file, k.reason)
		return true
	}
	return false
}

// gitLsFiles returns the tracked paths, repo-relative. Shared with
// trackedDockerfiles' enumeration rationale: git, not a filesystem walk, so
// gitignored output never leaks in and an untracked scratch file cannot change
// a verdict.
func gitLsFiles(t *testing.T, root string) []string {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		t.Fatalf("git -C %s ls-files: %v", root, err)
	}
	var files []string
	for _, p := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if p != "" {
			files = append(files, p)
		}
	}
	return files
}
