#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# Read-only compatibility guard for the WAL-identity storage transition.
# This reads 256-byte headers, never historical payloads or credentials. It is
# deliberately conservative: legacy history needs an explicit recovery choice.
set -eu
root=${1:-/data}
if [ ! -d "$root" ] || [ ! -r "$root" ]; then
  echo 'Cannot read the Core data directory.' >&2
  exit 2
fi
[ -d "$root/fractal" ] || exit 0

# The quick pass. The loop below starts nine programs for every partition, and
# an installation has one partition per series and period: tens of thousands
# take half a minute, a large history many minutes, in silence. Here every
# header goes through three programs in all: head writes the first 256 bytes of
# each file, od prints them one file a line, awk checks the same three things.
# It answers only "all are sound". On any doubt (a short file, a header that
# does not pass, a count that does not match because Core made a partition
# meanwhile) the loop below runs as before and gives the exact refusal.
count=$(find "$root/fractal" -type f -name '*.fpf' | wc -l | tr -d ' ')
[ "$count" -gt 0 ] || exit 0
echo "Reading the headers of $count history files ..." >&2
if [ -z "$(find "$root/fractal" -type f -name '*.fpf' -size -256c | head -n 1)" ] &&
   find "$root/fractal" -type f -name '*.fpf' -exec head -q -c 256 {} + 2>/dev/null |
     od -An -v -tx1 -w256 |
     awk -v want="$count" '
       NF != 256 { bad = 1 }
       ($1 $2 $3 $4 $5 $6 $7 $8) != "465046494c453031" { bad = 1 }
       ($49 $50 $51 $52 $53 $54 $55 $56) != "0000000000000000" && ($249 $250 $251 $252) != "574c5331" { bad = 1 }
       END { exit (bad || NR != want) ? 1 : 0 }'
then
  exit 0
fi
echo "Checking the history files one by one ..." >&2
find "$root/fractal" -type f -name '*.fpf' -exec sh -c '
  for partition do
    size=$(head -c 256 "$partition" | wc -c)
    [ "$size" -eq 256 ] || { echo "Incomplete partition header: $partition" >&2; exit 2; }
    magic=$(dd if="$partition" bs=1 count=8 2>/dev/null)
    [ "$magic" = FPFILE01 ] || { echo "Unknown partition format: $partition" >&2; exit 2; }
    points=$(od -An -tu1 -j48 -N8 "$partition" | tr -d " 0\n")
    marker=$(dd if="$partition" bs=1 skip=248 count=4 2>/dev/null | od -An -tx1 | tr -d " \n")
    if [ -n "$points" ] && [ "$marker" != 574c5331 ]; then
      echo "Legacy partition without WAL identity: $partition" >&2
      echo "Upgrade stopped before container replacement. Recover configuration into a fresh database, or migrate a verified clean checkpoint on a copy to retain history." >&2
      exit 2
    fi
  done
' sh {} +
