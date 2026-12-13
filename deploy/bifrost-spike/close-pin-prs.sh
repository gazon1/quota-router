#!/usr/bin/env bash
# Close the pull requests of the older publications before the new pin is
# written.
#
# The deployment pin lives in one pull request. The pull requests of the
# older publications, which used a branch of their own, are leftovers: the
# one that stays open can still be merged, and merging it rolls the
# deployment back to an older image. So the leftovers are closed before the
# pull request of the newest publication is created or updated, and the run
# proves that none of them is open any more.
#
# The script does the closing and the proof, so the order of the two is the
# order of the script and not the order of the lines of a workflow:
#
#   close-pin-prs.sh <pull-requests-to-close>
#
# <pull-requests-to-close> holds one number per line. The script talks to the
# repository through $GH_COMMAND (gh by default), so the proof of the order
# is a test of the script.
set -eu

list=${1:-}
gh=${GH_COMMAND:-gh}
branch=bifrost-image/pin

if [ -z "$list" ]; then
  echo "the list of the pull requests to close is missing" >&2
  exit 1
fi
if [ ! -f "$list" ]; then
  echo "the list of the pull requests to close cannot be read: $list" >&2
  exit 1
fi

# The leftovers are closed first: while one of them is open, it can still be
# merged over the pin of the newest publication.
while read -r number; do
  [ -n "${number:-}" ] || continue
  case "$number" in
    ''|*[!0-9]*)
      echo "the pull request $number has no number" >&2
      exit 1
      ;;
  esac
  "$gh" pr close "$number" --comment "the deployment pin is kept in one pull request"
done < "$list"

# The proof that no leftover is open any more. A leftover that stayed open
# means the publication cannot continue: the run fails instead of opening a
# pull request that a stale digest could be merged over.
remaining=$("$gh" pr list --state open --json number,headRefName \
  --jq '.[] | select(.headRefName | startswith("bifrost-image/")) | "\(.number) \(.headRefName)"')
while read -r number head; do
  [ -n "${number:-}" ] || continue
  if [ "$head" != "$branch" ]; then
    echo "the pull request $number of the branch $head is still open, and it can be merged over the newest pin" >&2
    exit 1
  fi
done <<EOF
$remaining
EOF
