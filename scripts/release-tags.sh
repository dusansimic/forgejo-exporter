#!/bin/sh
# Usage: release-tags.sh TAG
#
# Reads the tags of the git repository and prints, as KEY=VALUE lines, what the
# release of TAG may change:
#   version     TAG without "v"
#   minor       the X.Y tag to move, or empty
#   latest      true if the release moves "latest"
#   ignore_tags the tags that goreleaser must not use for the changelog
# A pre-release moves nothing. A release of an old branch does not move "latest".
set -eu

tag=${1:?usage: release-tags.sh TAG}
number='(0|[1-9][0-9]*)'
stable="^v$number\\.$number\\.$number\$"

# A Docker tag cannot contain "+", so build metadata is not permitted.
if ! printf '%s\n' "$tag" | grep -Eq "^v$number\\.$number\\.$number(-[0-9A-Za-z.-]+)?\$"; then
  echo "release-tags: $tag is not vX.Y.Z or vX.Y.Z-suffix" >&2
  exit 1
fi

version=${tag#v}
minor=
latest=false
ignore_tags=

if printf '%s\n' "$tag" | grep -Eq "$stable"; then
  # The changelog of a release starts at the last release, not at its last
  # release candidate.
  ignore_tags='*-*'
  tags=$( (git tag --list 'v*' && echo "$tag") | grep -E "$stable" | sort -V)
  line=${version%.*}
  if [ "$(printf '%s\n' "$tags" | grep -E "^v$line\\." | tail -n 1)" = "$tag" ]; then
    minor=$line
  fi
  if [ "$(printf '%s\n' "$tags" | tail -n 1)" = "$tag" ]; then
    latest=true
  fi
fi

printf 'version=%s\nminor=%s\nlatest=%s\nignore_tags=%s\n' "$version" "$minor" "$latest" "$ignore_tags"
