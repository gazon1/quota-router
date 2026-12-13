#!/usr/bin/env bash
# The deployment pin of the image lives in one pull request.
#
# Every publication of main updates the same pull request, so two
# publications cannot leave two pull requests open, and the pull request that
# is open always carries the digest of the newest publication. The pull
# requests of the older runs, which used a branch of their own, are closed:
# merging one of them would roll the deployment back to an older image.
#
# The script decides, it does not talk to the repository:
#
#   pin-pr.sh <open-pin-prs> 
#
# <open-pin-prs> holds one "<number> <head-branch>" per line, as the
# workflow reads them from the repository. The script writes to
# $GITHUB_OUTPUT:
#
#   branch=bifrost-image/pin   the branch every publication updates
#   close=<number>             a pull request to close, one line each
#
# A pull request whose branch is the branch of the pin is kept: it is the one
# the publication updates, and it holds the newest digest by construction.
set -eu

branch=bifrost-image/pin
output=${GITHUB_OUTPUT:-/dev/stdout}
list=${1:-}

if [ -z "$list" ]; then
  echo "the list of the open pin pull requests is missing" >&2
  exit 1
fi
if [ ! -f "$list" ]; then
  echo "the list of the open pin pull requests cannot be read: $list" >&2
  exit 1
fi

closes=()
while read -r number head; do
  [ -n "${number:-}" ] || continue
  case "$number" in
    ''|*[!0-9]*)
      echo "the pull request $number has no number" >&2
      exit 1
      ;;
  esac
  # The pull request of the pin itself is the one the publication updates.
  # Every other pull request of a publication is a leftover of an older run,
  # and a leftover must not be mergeable over a newer pin.
  if [ "$head" != "$branch" ]; then
    closes+=("$number")
  fi
done < "$list"

{
  echo "branch=$branch"
  if [ "${#closes[@]}" -gt 0 ]; then
    echo "close<<EOF"
    printf '%s\n' "${closes[@]}"
    echo "EOF"
  fi
} >> "$output"
