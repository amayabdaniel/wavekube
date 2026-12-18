#!/usr/bin/env bash
# Refuse when a test suite's directory holds no Go tests.
#
# `go test ./test/e2e/...` against an empty or absent tree prints
#   go: warning: "./test/e2e/..." matched no packages
#   no packages to test
# and exits 0. A Makefile target that stops there reports a pass for zero
# tests, and so does any CI job that calls it -- including this repository's
# `e2e` job, which stands up a kind cluster first.
#
# usage: hack/require-suite.sh <dir> <label> [hint]
set -euo pipefail

dir=${1:?usage: require-suite.sh <dir> <label> [hint]}
label=${2:?usage: require-suite.sh <dir> <label> [hint]}
hint=${3:-}

# -print -quit stops at the first hit (portable across BSD and GNU find).
# 2>/dev/null covers the absent-directory case: test/ is not tracked by git, so
# a fresh clone does not have it at all, which is the same "no suite" state.
found=$(find "$dir" -name '*_test.go' -print -quit 2>/dev/null || true)
if [ -n "$found" ]; then
	exit 0
fi

{
	echo "$label suite: no *_test.go under $dir/ -- the suite does not exist in this repository."
	echo "  'go test $dir/...' exits 0 printing \"no packages to test\", so running it here"
	echo "  would report a pass for zero tests."
	[ -n "$hint" ] && echo "  $hint"
	if [ "${ALLOW_ABSENT_SUITE:-0}" = "1" ]; then
		echo "  ALLOW_ABSENT_SUITE=1: downgraded to a warning, exiting 0."
	fi
} >&2

[ "${ALLOW_ABSENT_SUITE:-0}" = "1" ] && exit 0
exit 1
