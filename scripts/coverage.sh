#!/bin/sh
# Usage: coverage.sh PROFILE MINIMUM_PERCENT
set -eu

go tool cover -func="$1" | awk -v min="$2" '
  /^total:/ { sub(/%/, "", $3); total = $3 }
  END {
    printf "coverage of internal/: %s%% (minimum %s%%)\n", total, min
    if (total == "" || total + 0 < min + 0) exit 1
  }'
