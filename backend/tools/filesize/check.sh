#!/usr/bin/env bash
# Go file-size ratchet for the backend: no Go source file over 500 lines.
#
# Files that were already over the cap when the rule arrived are listed in
# tools/filesize/baseline.txt with their line count at that time. Such a
# file may shrink but never grow, and a file that is not listed may not pass
# 500 lines. Split by concern into same-package files instead of raising a
# number here.
#
#   tools/filesize/check.sh            check (exit 1 on a violation)
#   tools/filesize/check.sh --update   rewrite the baseline downwards:
#                                         drop files now under the cap and
#                                         lower the ones that shrank
#
# Not covered: tests, generated code, testdata, and code kept close to an
# upstream (third_party/, the encoding/xml and rclone crypt forks).
# Works with the bash 3.2 that macOS ships.
set -euo pipefail

cd "$(dirname "$0")/../.."
LIMIT=500
WARN=400
BASELINE=tools/filesize/baseline.txt
[[ -f "$BASELINE" ]] || : >"$BASELINE"

sizes=$(git ls-files -co --exclude-standard -z -- '*.go' |
  grep -zEv '(_test\.go$|\.pb\.go$|_mock\.go$|/testdata/|^third_party/|^internal/webdav/propfind/xml/|^internal/encryption/rclone/)' |
  xargs -0 wc -l | awk '$2 != "total" { print $1, $2 }')

report=$(awk -v limit="$LIMIT" -v warn="$WARN" '
  FNR == NR { if ($1 !~ /^#/ && NF == 2) cap[$2] = $1; next }
  $1 > limit {
    if (!($2 in cap))      printf "E error: %s has %d lines (limit %d); split it by concern\n", $2, $1, limit
    else if ($1 > cap[$2]) { printf "E error: %s grew to %d lines (baseline %d); it may only shrink\n", $2, $1, cap[$2]; printf "K %d %s\n", cap[$2], $2 }
    else                   printf "K %d %s\n", $1, $2
    next
  }
  $1 > warn { w++ }
  END { if (w) printf "N warning: %d file(s) are between %d and %d lines; split before they reach the cap\n", w, warn, limit }
' "$BASELINE" <(echo "$sizes"))

if [[ "${1:-}" == "--update" ]]; then
  {
    echo "# Files over $LIMIT lines when the cap was introduced: lines path."
    echo "# Entries only ever shrink or disappear; see tools/filesize/check.sh."
    echo "$report" | sed -n 's/^K //p' | sort -k2
  } >"$BASELINE"
  echo "baseline rewritten: $(grep -vc '^#' "$BASELINE") file(s) still over $LIMIT lines"
fi

echo "$report" | sed -n 's/^[EN] //p'
! echo "$report" | grep -q '^E '
