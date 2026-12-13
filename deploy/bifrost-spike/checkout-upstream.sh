#!/usr/bin/env bash
# Check out the pinned upstream source of the gateway image.
#
# The lock file names a tag and a commit. The checkout is the commit, and
# the tag of the checkout has to be the tag of the lock file: a source that
# moved under a moved tag fails the run instead of building a different
# image.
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

if [ ! -d "$target/.git" ]; then
  git clone --filter=blob:none "$repository" "$target"
fi
git -C "$target" checkout --force "$commit"
if [ "$(git -C "$target" rev-parse HEAD)" != "$commit" ]; then
  echo "the checkout of the pinned source is not the commit of the lock file" >&2
  exit 1
fi
if [ "$(git -C "$target" describe --tags --exact-match 2>/dev/null || true)" != "$tag" ]; then
  echo "the commit $commit is not the tag $tag of the lock file: the source moved under the tag" >&2
  exit 1
fi

echo "source=$target" >> "$output"
