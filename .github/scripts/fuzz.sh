#!/usr/bin/env bash
# Runs every fuzz target of one package for FUZZTIME (default 30s) each, one at a time (go test allows one -fuzz
# target per run). On a crash it prints the failing input from testdata/fuzz, since CI uploads no artifacts.
# Usage: .github/scripts/fuzz.sh ./pkg/tl
set -euo pipefail

pkg=${1:?usage: fuzz.sh <package dir, e.g. ./pkg/tl>}
fuzztime=${FUZZTIME:-30s}

targets=$(go test -run '^$' -list '^Fuzz' "$pkg" | grep '^Fuzz' || true)
if [ -z "$targets" ]; then
  echo "no fuzz targets in $pkg" >&2
  exit 1
fi

failed=0
for t in $targets; do
  echo "::group::$pkg $t ($fuzztime)"
  if ! go test -run '^$' -fuzz "^${t}\$" -fuzztime "$fuzztime" "$pkg"; then
    failed=1
    echo "::endgroup::"
    echo "FUZZ FAILURE in $pkg $t; failing inputs follow (replay: go test -run '$t/<file>' $pkg)"
    # Committed seeds are tracked; a crasher is the new, untracked file.
    git ls-files --others --exclude-standard -- "$pkg/testdata/fuzz/$t" | while read -r f; do
      echo "--- $f"
      cat "$f"
    done
  else
    echo "::endgroup::"
  fi
done
exit "$failed"
