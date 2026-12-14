#!/usr/bin/env bash
# Check out the pinned upstream source of the gateway image.
#
# The lock file names a tag and a commit. The checkout is the commit, and
# the tag of the upstream has to name that commit: a source that moved under
# a moved tag fails the run instead of building a different image.
#
# The checkout is asked of the upstream on every run, and the tree of the
# checkout has to be the tree of the commit: a checkout that is old, dirty or
# broken is not a source of truth, and the run fails instead of building it.
#
# The script takes the directory of the checkout:
#
#   checkout-upstream.sh /tmp/bifrost
#
# and writes its path to the output of the step:
#
#   source=/tmp/bifrost
set -eu

target=${1:-/tmp/bifrost}
output=${GITHUB_OUTPUT:-/dev/stdout}
root=$(cd "$(dirname "$0")/../.." && pwd)
lock="$root/deploy/bifrost-spike/bifrost-source.lock"

repository=$(sed -n 's/^repository=//p' "$lock")
tag=$(sed -n 's/^tag=//p' "$lock")
commit=$(sed -n 's/^commit=//p' "$lock")
if [ -z "$repository" ] || [ -z "$tag" ] || [ -z "$commit" ]; then
  echo "the lock file $lock does not name the repository, the tag and the commit of the source" >&2
  exit 1
fi

if [ -d "$target/.git" ]; then
  # A checkout of an earlier run is not a source of truth: the upstream is
  # asked again, and the tags are updated, so a tag that moved is seen.
  if git -C "$target" remote get-url origin >/dev/null 2>&1; then
    git -C "$target" remote set-url origin "$repository"
  else
    git -C "$target" remote add origin "$repository"
  fi
  if ! git -C "$target" fetch --force --tags origin; then
    echo "the upstream $repository could not be reached: the source of the image is unknown" >&2
    exit 1
  fi
elif [ -d "$target" ] && [ -n "$(ls -A "$target")" ]; then
  echo "the directory $target is not a checkout of the upstream source" >&2
  exit 1
else
  if ! git clone --filter=blob:none "$repository" "$target"; then
    echo "the upstream $repository could not be reached: the source of the image is unknown" >&2
    exit 1
  fi
fi

# The commit of the lock file is checked out by its name and not by a branch:
# a branch of the day is not the source of the image.
if ! git -C "$target" cat-file -e "$commit^{commit}" 2>/dev/null; then
  if ! git -C "$target" fetch --force origin "$commit"; then
    echo "the commit $commit of the lock file is not in the upstream $repository" >&2
    exit 1
  fi
fi
git -C "$target" checkout --force --detach "$commit"

if [ "$(git -C "$target" rev-parse HEAD)" != "$commit" ]; then
  echo "the checkout of the pinned source is not the commit of the lock file" >&2
  exit 1
fi

# The tag of the upstream has to name the commit of the lock file. A tag
# that moved names another commit, and the image of the other commit is a
# different image.
if ! moved=$(git -C "$target" rev-parse --verify --quiet "refs/tags/$tag^{commit}"); then
  echo "the tag $tag of the lock file is not in the upstream $repository" >&2
  exit 1
fi
if [ "$moved" != "$commit" ]; then
  echo "the tag $tag of the lock file names the commit $moved and not the commit $commit: the source moved under the tag" >&2
  exit 1
fi

# The build reads the tree of the checkout, so the tree has to be the tree
# of the commit: a file that nobody committed is a source of a different
# image, and a run that builds it publishes a digest nobody can rebuild.
if [ -n "$(git -C "$target" status --porcelain)" ]; then
  echo "the checkout of the pinned source is not the tree of the commit $commit" >&2
  exit 1
fi

echo "source=$target" >> "$output"
